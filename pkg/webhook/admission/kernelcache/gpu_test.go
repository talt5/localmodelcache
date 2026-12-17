/*
Copyright 2026 The LocalModelCache Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kernelcache

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
)

const (
	teslaT4  = "Tesla T4"
	nvidiaL4 = "NVIDIA L4"
	a100     = "NVIDIA A100-SXM4-80GB"
)

// gpuCluster has kernel cache nodes with GPUs, and a Deployment whose Pods capture.
type gpuCluster struct {
	*podMutatorFixture
	mutator *PodMutator
}

func newGPUCluster(t *testing.T) *gpuCluster {
	t.Helper()
	fixture := newPodMutatorFixture()
	fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
	runtime := &fixture.pod.Spec.Containers[0]
	runtime.Env = []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}
	runtime.Resources.Limits = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
	runtime.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)}}}
	mutator := fixture.mutator(t, `{"enabled": true, "artifactSecurity": {"mode": "none"}, "mcvImage": "example/mcv:test", "registry": {"endpoint": "registry.example:5000"}}`)
	return &gpuCluster{podMutatorFixture: fixture, mutator: mutator}
}

// addNode adds a node whose agent reports GPU models, and which has the listed caches.
func (c *gpuCluster) addNode(t *testing.T, name string, resourceName corev1.ResourceName, models []string, caches ...v1alpha1.KernelCache) {
	t.Helper()
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"kubernetes.io/hostname": name}}}
	if resourceName != "" {
		node.Status.Allocatable = corev1.ResourceList{resourceName: resource.MustParse("1")}
	}
	require.NoError(t, c.mutator.Client.Create(t.Context(), node))
	kernelCacheNode := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.KernelCacheNodeStatus{
		GPUModels: models, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{},
	}}
	for _, cache := range caches {
		kernelCacheNode.Status.CacheStatus[cache.Namespace+"/"+cache.Name] = kernelCacheNodeInfo(cache, v1alpha1.KernelCacheNodePreparationStateReady)
	}
	require.NoError(t, c.mutator.Client.Create(t.Context(), kernelCacheNode))
}

// cache adds a ready KernelCache that fits the Pod's Deployment, made for a GPU model.
func (c *gpuCluster) cache(t *testing.T, name, model string) v1alpha1.KernelCache {
	t.Helper()
	identified := c.pod.DeepCopy()
	identified.Namespace = "team"
	identified.Labels[constants.KernelCacheWorkloadLabelKey] = "vllm"
	identity, err := identityForPod(identified, "hf://Qwen/Qwen3-0.6B")
	require.NoError(t, err)
	cache := readyCache(name, identity)
	cache.Spec.Artifact.GPUModel = model
	cache.Spec.Artifact.CachePaths[0].ContainerName = ""
	cache.Spec.Artifact.CachePaths[0].ContainerPath = ""
	require.NoError(t, c.mutator.Client.Create(t.Context(), &cache))
	return cache
}

func (c *gpuCluster) capture(t *testing.T, model string, phase v1alpha1.KernelCacheCapturePhase) {
	t.Helper()
	require.NoError(t, c.mutator.Client.Create(t.Context(), &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: constants.KernelCacheCaptureRevisionName("vllm", "669889f77f", model)},
		Spec:       v1alpha1.KernelCacheCaptureSpec{GPUModel: model, TargetImage: constants.KernelCacheGPUTargetImage("registry.example:5000/team/own:v1", model)},
		Status:     v1alpha1.KernelCacheCaptureStatus{Phase: phase},
	}))
}

// admit returns the Pod as the webhook changes it.
func (c *gpuCluster) admit(t *testing.T) *corev1.Pod {
	t.Helper()
	request := podCreateRequest(t, c.pod)
	return patchedPod(t, request, c.mutator.Handle(t.Context(), request))
}

func patchedPod(t *testing.T, request admission.Request, response admission.Response) *corev1.Pod {
	t.Helper()
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Warnings)
	raw, err := json.Marshal(response.Patches)
	require.NoError(t, err)
	patch, err := jsonpatch.DecodePatch(raw)
	require.NoError(t, err)
	patched, err := patch.Apply(request.Object.Raw)
	require.NoError(t, err)
	pod := &corev1.Pod{}
	require.NoError(t, json.Unmarshal(patched, pod))
	return pod
}

// offeredModels are the GPU models of the caches that the linker can choose from.
func offeredModels(t *testing.T, pod *corev1.Pod) []string {
	t.Helper()
	index := findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName)
	if index < 0 {
		return nil
	}
	var models []string
	for group := range slices.Chunk(pod.Spec.InitContainers[index].Args[2:], 4) {
		require.Len(t, group, 4)
		models = append(models, group[0])
	}
	return models
}

func hasSidecar(pod *corev1.Pod) bool {
	return findContainerIndex(pod.Spec.Containers, sidecarName) >= 0
}

// The scheduler picks the node after the webhook ran, so a Pod gets the cache of each GPU model
// that it can land on.
func TestPodGetsACacheForEachGPUModel(t *testing.T) {
	cluster := newGPUCluster(t)
	t4, l4 := cluster.cache(t, "t4", teslaT4), cluster.cache(t, "l4", nvidiaL4)
	// A second cache for the same GPU is not mounted: the linker could load only one.
	again := cluster.cache(t, "t4-again", teslaT4)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4, again)
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4}, l4)

	pod := cluster.admit(t)
	require.ElementsMatch(t, []string{teslaT4, nvidiaL4}, offeredModels(t, pod))
	require.ElementsMatch(t, []string{"team/t4", "team/l4"}, constants.KernelCacheUsageRefs(pod.Annotations))
	require.False(t, hasSidecar(pod), "every GPU model has a cache")

	// Each cache is in a volume of its own, and they share the folder that the runtime reads.
	linker := pod.Spec.InitContainers[0]
	var images []string
	for _, volume := range pod.Spec.Volumes {
		if volume.Image != nil {
			images = append(images, volume.Name)
		}
	}
	targets := make([]string, 0, len(linker.Args)/4)
	for group := range slices.Chunk(linker.Args[2:], 4) {
		targets = append(targets, group[3])
		require.True(t, slices.ContainsFunc(linker.VolumeMounts, func(mount corev1.VolumeMount) bool {
			return mount.ReadOnly && strings.HasPrefix(group[2], mount.MountPath+"/")
		}), group[2])
	}
	require.Equal(t, []string{"kernel-cache-source-0", "kernel-cache-source-1"}, images)
	require.Equal(t, []string{"/cache/vllm", "/cache/vllm"}, targets)
	for _, container := range []corev1.Container{linker, pod.Spec.Containers[0]} {
		paths := map[string]bool{}
		for _, mount := range container.VolumeMounts {
			require.False(t, paths[mount.MountPath], "the API server refuses two mounts at one path")
			paths[mount.MountPath] = true
		}
	}
	// The webhook never takes part in scheduling.
	require.Empty(t, pod.Spec.NodeSelector)
	require.Nil(t, pod.Spec.Affinity)
	require.Equal(t, cluster.pod.Spec.Containers[0].Resources, pod.Spec.Containers[0].Resources)
}

// A volume of the Pod with the name of one of the webhook's does not stop the cache.
func TestCacheVolumeAvoidsThePodsVolumes(t *testing.T) {
	cluster := newGPUCluster(t)
	cluster.pod.Spec.Volumes = []corev1.Volume{{Name: "kernel-cache-source-0"}, {Name: "kernel-cache-runtime-0"}}
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, cluster.cache(t, "t4", teslaT4))
	pod := cluster.admit(t)
	require.Equal(t, []string{teslaT4}, offeredModels(t, pod))
	names := make([]string, 0, len(pod.Spec.Volumes))
	for _, volume := range pod.Spec.Volumes {
		names = append(names, volume.Name)
	}
	require.Equal(t, []string{"kernel-cache-source-0", "kernel-cache-runtime-0", "kernel-cache-source-1", "kernel-cache-runtime-1"}, names)
}

func TestPodGetsOnlyTheGPUModelsItCanLandOn(t *testing.T) {
	const t4Slice = teslaT4 + " MIG 1g.10gb"
	affinity := func(operator corev1.NodeSelectorOperator, name string) *corev1.Affinity {
		return &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key: "kubernetes.io/hostname", Operator: operator, Values: []string{name},
			}}}},
		}}}
	}
	tests := []struct {
		name   string
		change func(*corev1.PodSpec)
		want   []string
	}{
		{name: "any node with a GPU", change: func(*corev1.PodSpec) {}, want: []string{teslaT4, nvidiaL4}},
		{name: "node selector", change: func(spec *corev1.PodSpec) { spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "l4"} }, want: []string{nvidiaL4}},
		{name: "required affinity", change: func(spec *corev1.PodSpec) { spec.Affinity = affinity(corev1.NodeSelectorOpNotIn, "l4") }, want: []string{teslaT4}},
		{name: "preferred affinity does not bind", change: func(spec *corev1.PodSpec) {
			spec.Affinity = affinity(corev1.NodeSelectorOpIn, "l4")
			required := spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			spec.Affinity.NodeAffinity = &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: required.NodeSelectorTerms[0]}}}
		}, want: []string{teslaT4, nvidiaL4}},
		// KAI Scheduler shares a GPU between Pods that request none from Kubernetes.
		{name: "no GPU request", change: func(spec *corev1.PodSpec) { spec.Containers[0].Resources = corev1.ResourceRequirements{} }, want: []string{"", teslaT4, nvidiaL4}},
		{name: "MIG slice", change: func(spec *corev1.PodSpec) {
			spec.Containers[0].Resources.Limits = corev1.ResourceList{"nvidia.com/mig-1g.10gb": resource.MustParse("1")}
		}, want: []string{t4Slice}},
		// No node offers the GPU now. Once one does, the linker still checks it.
		{name: "selector that fits no node", change: func(spec *corev1.PodSpec) { spec.NodeSelector = map[string]string{"gpu": "soon"} }, want: []string{"", teslaT4, nvidiaL4}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			caches := []v1alpha1.KernelCache{
				cluster.cache(t, "cpu", ""), cluster.cache(t, "t4", teslaT4), cluster.cache(t, "l4", nvidiaL4), cluster.cache(t, "slice", t4Slice),
				// The L4 node offers no slices.
				cluster.cache(t, "l4-slice", nvidiaL4+" MIG 1g.10gb"),
			}
			cluster.addNode(t, "cpu", "", nil, caches...)
			cluster.addNode(t, "t4", "nvidia.com/gpu", []string{teslaT4})
			cluster.addNode(t, "l4", "nvidia.com/gpu", []string{nvidiaL4})
			cluster.addNode(t, "mig", "nvidia.com/mig-1g.10gb", []string{teslaT4})
			cluster.addNode(t, "mixed", "nvidia.com/gpu", []string{teslaT4, a100})
			test.change(&cluster.pod.Spec)
			require.ElementsMatch(t, test.want, offeredModels(t, cluster.admit(t)))
		})
	}
}

// A Pod captures when it can land on a GPU model that has neither a cache nor a finished capture.
func TestSidecarForGPUModelsWithoutACache(t *testing.T) {
	tests := []struct {
		name   string
		models []string
		caches []string
		// finished and running are the models whose capture ended or has not.
		finished, running []string
		want              bool
	}{
		{name: "first Pod", models: []string{teslaT4}, want: true},
		{name: "cached", models: []string{teslaT4}, caches: []string{teslaT4}},
		{name: "new GPU model", models: []string{teslaT4, nvidiaL4}, caches: []string{teslaT4}, finished: []string{teslaT4}, want: true},
		{name: "cached and captured without success", models: []string{teslaT4, nvidiaL4}, caches: []string{teslaT4}, finished: []string{nvidiaL4}},
		{name: "cache was deleted", models: []string{teslaT4}, finished: []string{teslaT4}},
		{name: "capture goes on", models: []string{teslaT4, nvidiaL4}, caches: []string{teslaT4}, running: []string{nvidiaL4}, want: true},
		{name: "captured before this release", models: []string{teslaT4}, caches: []string{""}, finished: []string{""}, want: true},
		{name: "no node is known", want: true},
		{name: "no node is known, cached", caches: []string{teslaT4}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			var caches []v1alpha1.KernelCache
			for _, model := range test.caches {
				caches = append(caches, cluster.cache(t, "cache"+gpumodel.Slug(model), model))
			}
			// A node that the Pod cannot use holds the caches.
			cluster.addNode(t, "holder", "", nil, caches...)
			for _, model := range test.models {
				cluster.addNode(t, gpumodel.Slug(model), "nvidia.com/gpu", []string{model})
			}
			for _, model := range test.finished {
				cluster.capture(t, model, v1alpha1.KernelCacheCapturePhaseComplete)
			}
			for _, model := range test.running {
				cluster.capture(t, model, v1alpha1.KernelCacheCapturePhaseCapturing)
			}
			pod := cluster.admit(t)
			require.Equal(t, test.want, hasSidecar(pod))
			if !test.want {
				require.NotContains(t, pod.Annotations, reporter.AccessSecretAnnotation)
				return
			}
			// The sidecar learns the GPU model from the linker, and the controller sets the names.
			linker, sidecar := pod.Spec.InitContainers[0], pod.Spec.Containers[1]
			require.Equal(t, kernelCacheLinkerName, linker.Name)
			require.Equal(t, linkerDecisionFile, containerEnvValue(linker, linkerDecisionFileEnv))
			require.Equal(t, linkerDecisionFile, containerEnvValue(sidecar, sidecarDecisionFileEnv))
			for _, container := range []corev1.Container{linker, sidecar} {
				require.True(t, slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
					return mount.Name == linkerDecisionVolumeName && mount.MountPath == linkerDecisionMountPath
				}), container.Name)
			}
			var config captureconfig.CaptureConfig
			require.NoError(t, json.Unmarshal([]byte(containerEnvValue(sidecar, captureconfig.CaptureConfigEnv)), &config))
			require.Equal(t, "vllm-kcc-669889f77f", config.Capture.Name)
			require.Equal(t, constants.KernelCacheTargetImage("registry.example:5000", "team", "vllm", "669889f77f"), config.TargetImage)
		})
	}
}

// Each Pod has an access Secret of its own: two GPU models can capture at once.
func TestCapturePodsDoNotShareAccess(t *testing.T) {
	cluster := newGPUCluster(t)
	first, second := cluster.admit(t), cluster.admit(t)
	require.NotEmpty(t, first.Annotations[reporter.AccessSecretAnnotation])
	require.NotEqual(t, first.Annotations[reporter.AccessSecretAnnotation], second.Annotations[reporter.AccessSecretAnnotation])
}

// The API server calls the webhook again when a later one changed the Pod.
func TestPodMutatorRunsOnce(t *testing.T) {
	cluster := newGPUCluster(t)
	cluster.addNode(t, "t4", "nvidia.com/gpu", []string{teslaT4}, cluster.cache(t, "t4", teslaT4))
	cluster.addNode(t, "l4", "nvidia.com/gpu", []string{nvidiaL4})
	cluster.pod = cluster.admit(t)
	require.True(t, hasSidecar(cluster.pod))
	require.Equal(t, cluster.pod, cluster.admit(t))
}

// Sidecar injection only decides about captures. The GPU check stays.
func TestLinkerWithoutSidecarInjection(t *testing.T) {
	cluster := newGPUCluster(t)
	cluster.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "false"
	cluster.addNode(t, "t4", "nvidia.com/gpu", []string{teslaT4}, cluster.cache(t, "t4", teslaT4))
	cluster.addNode(t, "l4", "nvidia.com/gpu", []string{nvidiaL4})
	pod := cluster.admit(t)
	require.Equal(t, []string{teslaT4}, offeredModels(t, pod))
	require.False(t, hasSidecar(pod))
}

// The linker's image runs as root, which a Pod that must run as non-root refuses, also when the
// linker only finds the GPU model for a capture.
func TestLinkerOfANonRootPodHasAUser(t *testing.T) {
	cluster := newGPUCluster(t)
	require.NoError(t, cluster.mutator.Client.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}))
	cluster.pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true)}
	pod := cluster.admit(t)
	require.True(t, hasSidecar(pod))
	require.Equal(t, new(kernelCacheLinkerUser), pod.Spec.InitContainers[0].SecurityContext.RunAsUser)
}
