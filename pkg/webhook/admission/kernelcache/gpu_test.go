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
	"fmt"
	"path"
	"slices"
	"strings"
	"testing"

	jsonpatch "github.com/evanphx/json-patch/v5"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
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
		GPUModels: models, CPUModels: []string{testCPU}, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{},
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
	identity, err := identityForPod(identified, "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders())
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
	// The nodes without a GPU have the test's CPU.
	target := gpumodel.TargetOf(model, testCPU)
	require.NoError(t, c.mutator.Client.Create(t.Context(), &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: constants.KernelCacheCaptureRevisionName("vllm", "669889f77f", target.Name())},
		Spec:       v1alpha1.KernelCacheCaptureSpec{GPUModel: target.GPUModel, CPUModel: target.CPUModel, TargetImage: constants.KernelCacheGPUTargetImage("registry.example:5000/team/own:v1", target.Name())},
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
	for group := range slices.Chunk(pod.Spec.InitContainers[index].Args[2:], 5) {
		require.Len(t, group, 5)
		models = append(models, group[0])
	}
	return models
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
	require.False(t, hasCapturePlan(pod), "every GPU model has a cache")

	// Each cache is in a volume of its own, and they share the folder that the runtime reads.
	linker := pod.Spec.InitContainers[0]
	var images []string
	for _, volume := range pod.Spec.Volumes {
		if volume.Image != nil {
			images = append(images, volume.Name)
		}
	}
	targets := make([]string, 0, len(linker.Args)/5)
	for group := range slices.Chunk(linker.Args[2:], 5) {
		targets = append(targets, group[4])
		require.True(t, slices.ContainsFunc(linker.VolumeMounts, func(mount corev1.VolumeMount) bool {
			return mount.ReadOnly && strings.HasPrefix(group[3], mount.MountPath+"/")
		}), group[3])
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

// The controller checks that the runtime used the cache that the linker loaded, also in a Pod that
// captures nothing, since every GPU model it can land on has a cache.
func TestPodCarriesTheCheckOfEachCache(t *testing.T) {
	cluster := newGPUCluster(t)
	t4, l4 := cluster.cache(t, "t4", teslaT4), cluster.cache(t, "l4", nvidiaL4)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4)
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4}, l4)

	pod := cluster.admit(t)
	require.False(t, hasCapturePlan(pod))
	check, found, err := captureconfig.CheckOf(pod)
	require.NoError(t, err)
	require.True(t, found)
	require.Len(t, check.Caches, 2)
	volumes := map[string]corev1.Volume{}
	for _, volume := range pod.Spec.Volumes {
		volumes[volume.Name] = volume
	}
	runtime := pod.Spec.Containers[0]
	for _, cache := range []v1alpha1.KernelCache{t4, l4} {
		settings, found := check.Cache(cache.Namespace + "/" + cache.Name)
		require.True(t, found, cache.Name)
		require.NotNil(t, volumes[settings.Volume].Image, settings.Volume)
		// The check reads the folder that the linker links for this cache.
		linker := pod.Spec.InitContainers[0]
		mount := linker.VolumeMounts[slices.IndexFunc(linker.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.Name == settings.Volume })]
		var sources []string
		for group := range slices.Chunk(linker.Args[2:], 5) {
			if group[2] == settings.KernelCache {
				sources = append(sources, group[3])
			}
		}
		require.Equal(t, []string{path.Join(mount.MountPath, settings.Path)}, sources)
		require.Equal(t, "io.vllm.cache", settings.Path)
		require.Equal(t, runtime.Name, settings.ContainerName)
		require.True(t, slices.ContainsFunc(runtime.VolumeMounts, func(mount corev1.VolumeMount) bool {
			return mount.Name == settings.CacheVolume.Name && mount.MountPath == "/cache/vllm" && mount.SubPath == settings.CacheVolume.SubPath
		}), "the runtime's cache folder")
	}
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
			require.Equal(t, test.want, hasCapturePlan(pod))
			require.Len(t, pod.Spec.Containers, 1, "the Pod gets no capture container")
			if !test.want {
				return
			}
			// The linker finds the GPU model, and the controller names the capture of that model.
			require.Equal(t, kernelCacheLinkerName, pod.Spec.InitContainers[0].Name)
			require.Equal(t, constants.KernelCacheTargetImage("registry.example:5000", "team", "vllm", "669889f77f"), capturePlan(t, pod).TargetImage)
		})
	}
}

// A Pod that loads the cache of one GPU model and captures for another records the identity that
// the later Pods of its Deployment look for. The variables that the webhook adds for the cache it
// mounts do not count: those Pods do not have them yet when the webhook looks for their caches.
func TestCaptureNextToACacheKeepsTheIdentity(t *testing.T) {
	for name, test := range map[string]struct {
		env      []corev1.EnvVar
		variable string
		want     string
	}{
		"the runtime sets VLLM_CACHE_ROOT": {
			env: []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}, variable: "CUDA_CACHE_PATH", want: "/cache/vllm/nv",
		},
		"the runtime sets nothing": {variable: "SGLANG_CACHE_DIR", want: "/var/cache/vllm/sglang"},
		"the runtime puts a cache elsewhere": {
			env: []corev1.EnvVar{{Name: "CUDA_CACHE_PATH", Value: "/elsewhere/nv"}}, variable: "CUDA_CACHE_PATH", want: "/elsewhere/nv",
		},
		"the runtime sets other variables": {
			env:      []corev1.EnvVar{{Name: "VLLM_USE_DEEP_GEMM", Value: "1"}, {Name: "TRITON_CACHE_AUTOTUNING", Value: "1"}},
			variable: "TRITON_CACHE_DIR", want: "/var/cache/vllm/triton",
		},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			cluster.pod.Spec.Containers[0].Env = test.env
			cache := cluster.cache(t, "cache-t4", teslaT4)
			cluster.addNode(t, "holder", "", nil, cache)
			cluster.addNode(t, gpumodel.Slug(teslaT4), "nvidia.com/gpu", []string{teslaT4})
			cluster.addNode(t, gpumodel.Slug(nvidiaL4), "nvidia.com/gpu", []string{nvidiaL4})

			pod := cluster.admit(t)
			require.Equal(t, []string{teslaT4}, offeredModels(t, pod))
			require.Equal(t, test.want, containerEnvValue(pod.Spec.Containers[0], test.variable))
			require.Equal(t, cache.Spec.Artifact.Identity.Factors[cacheidentity.RuntimeEnvHashFactor], capturePlan(t, pod).RuntimeInfo.RuntimeEnvHash)
		})
	}
}

// The API server calls the webhook again when a later one changed the Pod.
func TestPodMutatorRunsOnce(t *testing.T) {
	cluster := newGPUCluster(t)
	cluster.addNode(t, "t4", "nvidia.com/gpu", []string{teslaT4}, cluster.cache(t, "t4", teslaT4))
	cluster.addNode(t, "l4", "nvidia.com/gpu", []string{nvidiaL4})
	cluster.pod = cluster.admit(t)
	require.True(t, hasCapturePlan(cluster.pod))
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
	require.False(t, hasCapturePlan(pod))
}

// The linker's image runs as root, which a Pod that must run as non-root refuses, also when the
// linker only finds the GPU model for a capture.
func TestLinkerOfANonRootPodHasAUser(t *testing.T) {
	cluster := newGPUCluster(t)
	require.NoError(t, cluster.mutator.Client.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}}))
	cluster.pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsNonRoot: new(true)}
	pod := cluster.admit(t)
	require.True(t, hasCapturePlan(pod))
	require.Equal(t, new(kernelCacheLinkerUser), pod.Spec.InitContainers[0].SecurityContext.RunAsUser)
}

// offeredTargets are what the caches that the linker can choose from were made for.
func offeredTargets(t *testing.T, pod *corev1.Pod) []gpumodel.Target {
	t.Helper()
	index := findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName)
	if index < 0 {
		return nil
	}
	var targets []gpumodel.Target
	for group := range slices.Chunk(pod.Spec.InitContainers[index].Args[2:], 5) {
		targets = append(targets, gpumodel.Target{GPUModel: group[0], CPUModel: group[1]})
	}
	return targets
}

// A Pod without a GPU gets the cache of each CPU model that it can land on, and captures on a CPU
// model without one. A cache that does not name its CPU, as one captured before this release, is
// for no node.
func TestPodGetsACacheForEachCPUModel(t *testing.T) {
	const xeon = "Intel(R) Xeon(R) Platinum 8488C"
	tests := []struct {
		name string
		// nodes are the CPU models of the nodes, one node each; "" names none.
		nodes []string
		// caches are the CPU models of the caches; "" names none.
		caches []string
		// finished are the CPU models whose capture ended; "" is a capture of an earlier release.
		finished    []string
		wantOffered []string
		wantCapture bool
	}{
		{name: "the cache of the CPU", nodes: []string{testCPU}, caches: []string{testCPU}, wantOffered: []string{testCPU}},
		{name: "a cache of another CPU", nodes: []string{testCPU}, caches: []string{xeon}, wantCapture: true},
		{name: "two CPU models, one cache", nodes: []string{testCPU, xeon}, caches: []string{testCPU}, wantOffered: []string{testCPU}, wantCapture: true},
		{name: "two CPU models, two caches", nodes: []string{testCPU, xeon}, caches: []string{testCPU, xeon}, wantOffered: []string{testCPU, xeon}},
		{name: "captured before this release", nodes: []string{testCPU}, caches: []string{""}, finished: []string{""}, wantCapture: true},
		{name: "captured without success", nodes: []string{testCPU}, finished: []string{testCPU}},
		// The linker of such a node captures nothing.
		{name: "no node names its CPU", nodes: []string{""}, caches: []string{testCPU}, wantOffered: []string{testCPU}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			delete(cluster.pod.Spec.Containers[0].Resources.Limits, "nvidia.com/gpu")
			var caches []v1alpha1.KernelCache
			for index, cpu := range test.caches {
				cache := cluster.cache(t, fmt.Sprintf("cache-%d", index), "")
				cache.Spec.Artifact.CPUModel = cpu
				require.NoError(t, cluster.mutator.Client.Update(t.Context(), &cache))
				caches = append(caches, cache)
			}
			for index, cpu := range test.nodes {
				name := fmt.Sprintf("node-%d", index)
				cluster.addNode(t, name, "", nil, caches...)
				node := &v1alpha1.KernelCacheNode{}
				require.NoError(t, cluster.mutator.Client.Get(t.Context(), client.ObjectKey{Name: name}, node))
				node.Status.CPUModels = nil
				if cpu != "" {
					node.Status.CPUModels = []string{cpu}
				}
				require.NoError(t, cluster.mutator.Client.Update(t.Context(), node))
			}
			for _, cpu := range test.finished {
				name := constants.KernelCacheCaptureRevisionName("vllm", "669889f77f", cpu)
				require.NoError(t, cluster.mutator.Client.Create(t.Context(), &v1alpha1.KernelCacheCapture{
					ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name},
					Spec:       v1alpha1.KernelCacheCaptureSpec{CPUModel: cpu},
					Status:     v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseComplete},
				}))
			}
			pod := cluster.admit(t)
			targets := offeredTargets(t, pod)
			offered := make([]string, 0, len(targets))
			for _, target := range targets {
				require.Empty(t, target.GPUModel)
				offered = append(offered, target.CPUModel)
			}
			require.ElementsMatch(t, test.wantOffered, offered)
			require.Equal(t, test.wantCapture, hasCapturePlan(pod))
		})
	}
}
