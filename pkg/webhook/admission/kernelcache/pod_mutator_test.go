/*
Copyright 2026 The KServe Authors.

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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
	"github.com/talt5/localmodelcache/pkg/utils"
)

// podMutatorFixture is a vLLM Deployment, its ReplicaSet and a Pod about to be created from it.
type podMutatorFixture struct {
	deployment *appsv1.Deployment
	replicaSet *appsv1.ReplicaSet
	pod        *corev1.Pod
}

func newPodMutatorFixture() *podMutatorFixture {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "vllm", Namespace: "team", UID: types.UID("deployment-uid"),
	}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "vllm-669889f77f", Namespace: "team", UID: types.UID("replicaset-uid"),
		Labels: map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "669889f77f"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
			deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"),
		)},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "vllm-669889f77f-",
			Labels:       map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "669889f77f"},
			Annotations: map[string]string{
				constants.KernelCacheSupportedAnnotationKey:        "true",
				constants.KernelCacheModelURIAnnotationKey:         "hf://Qwen/Qwen3-0.6B",
				constants.KernelCacheSidecarInjectionAnnotationKey: "false",
			},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
				replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"),
			)},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.10.0"}}},
	}
	return &podMutatorFixture{deployment: deployment, replicaSet: replicaSet, pod: pod}
}

// mutator admits the fixture's Pod with these kernel cache settings, in a cluster with the
// fixture's Deployment and ReplicaSet and the objects given.
func (f *podMutatorFixture) mutator(t *testing.T, kernelCacheJSON string, objects ...client.Object) *PodMutator {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{kernelcacheconfig.KernelCacheConfigKeyName: kernelCacheJSON},
	}
	return &PodMutator{
		Client:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(append([]client.Object{f.deployment, f.replicaSet}, objects...)...).Build(),
		Clientset: k8sfake.NewSimpleClientset(configMap),
		Decoder:   admission.NewDecoder(scheme),
	}
}

func podCreateRequest(t *testing.T, pod *corev1.Pod) admission.Request {
	t.Helper()
	raw, err := json.Marshal(pod)
	require.NoError(t, err)
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		UID:       types.UID("1"),
		Namespace: "team",
		Operation: admissionv1.Create,
		Object:    runtime.RawExtension{Raw: raw},
	}}
}

// patchedLabel returns the value the response's JSON patch sets for the workload label, or "".
func patchedLabel(response admission.Response) string {
	for _, op := range response.Patches {
		if op.Path == "/metadata/labels/local.cache.ai~1kernelcache-workload" {
			value, _ := op.Value.(string)
			return value
		}
		if op.Path == "/metadata/labels" {
			if labels, ok := op.Value.(map[string]any); ok {
				value, _ := labels[constants.KernelCacheWorkloadLabelKey].(string)
				return value
			}
		}
	}
	return ""
}

const enabledKernelCache = `{"enabled": true, "artifactSecurity": {"mode": "none"}}`

func TestPodMutatorLabelsOptedInDeploymentPods(t *testing.T) {
	fixture := newPodMutatorFixture()
	response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Warnings)
	require.Equal(t, "vllm", patchedLabel(response), "the Pod should carry its Deployment's name")
}

func TestPodMutatorIgnoresPodsWithoutTheOptIn(t *testing.T) {
	fixture := newPodMutatorFixture()
	delete(fixture.pod.Annotations, constants.KernelCacheSupportedAnnotationKey)
	response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed)
	require.Empty(t, response.Patches)
}

func TestPodMutatorIgnoresPodsWhenKernelCacheIsDisabled(t *testing.T) {
	fixture := newPodMutatorFixture()
	response := fixture.mutator(t, `{"enabled": false, "artifactSecurity": {"mode": "none"}}`).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed)
	require.Empty(t, response.Patches)
}

func TestPodMutatorWarnsForPodsWithoutADeployment(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.OwnerReferences = nil
	response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed)
	require.Empty(t, response.Patches)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "not owned by a Deployment")
}

// A typo in the annotation costs the kernel cache, not the Pod.
func TestPodMutatorAdmitsPodsWithAnInvalidSidecarInjectionValue(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "yes"
	response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Patches)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], constants.KernelCacheSidecarInjectionAnnotationKey)
}

func TestPodMutatorWarnsWhenTheRuntimeContainerIsAmbiguous(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.Spec.Containers = append(fixture.pod.Spec.Containers, corev1.Container{Name: "proxy", Image: "proxy:latest"})
	response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed)
	require.Empty(t, response.Patches)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], constants.KernelCacheContainerAnnotationKey)

	// Naming the runtime container resolves it.
	fixture.pod.Annotations[constants.KernelCacheContainerAnnotationKey] = "vllm"
	response = fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Equal(t, "vllm", patchedLabel(response))
}

func TestPodMutatorAdmitsPodsItCannotCapture(t *testing.T) {
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8000)}}}
	tests := map[string]struct {
		probe   *corev1.Probe
		warning string
	}{
		"no readiness probe": {warning: "readinessProbe"},
		"no registry":        {probe: probe, warning: "kernelcache.registry.endpoint"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
			fixture.pod.Spec.Containers[0].ReadinessProbe = tc.probe

			response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))

			require.True(t, response.Allowed, response.Result)
			require.Len(t, response.Warnings, 1)
			require.Contains(t, response.Warnings[0], tc.warning)
			require.Equal(t, "vllm", patchedLabel(response))
			for _, op := range response.Patches {
				require.NotContains(t, op.Path, "/spec", "the Pod spec must not be changed")
			}
		})
	}
}

// mountableFixture has a ready KernelCache that matches its Pod.
func mountableFixture(t *testing.T) (*podMutatorFixture, *PodMutator) {
	t.Helper()
	return mountableFixtureWithImage(t, "")
}

// mountableFixtureWithImage is mountableFixture with the cache at an image reference; empty keeps
// the default.
func mountableFixtureWithImage(t *testing.T, imageReference string) (*podMutatorFixture, *PodMutator) {
	t.Helper()
	fixture := newPodMutatorFixture()
	fixture.pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}
	identified := fixture.pod.DeepCopy()
	identified.Namespace = "team"
	identified.Labels[constants.KernelCacheWorkloadLabelKey] = "vllm"
	identity, err := identityForPod(identified, "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("captured", identity)
	cache.Spec.Artifact.CachePaths[0].ContainerName = ""
	cache.Spec.Artifact.CachePaths[0].ContainerPath = ""
	if imageReference != "" {
		cache.Spec.Artifact.ImageReference = imageReference
	}
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	mutator := fixture.mutator(t, enabledKernelCache)
	require.NoError(t, mutator.Client.Create(t.Context(), &cache))
	require.NoError(t, mutator.Client.Create(t.Context(), &node))
	return fixture, mutator
}

func patchesSpec(response admission.Response) bool {
	for _, op := range response.Patches {
		if strings.HasPrefix(op.Path, "/spec") {
			return true
		}
	}
	return false
}

func TestPodMutatorMountsAMatchingCache(t *testing.T) {
	fixture, mutator := mountableFixture(t)
	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Warnings)
	require.True(t, patchesSpec(response))
}

// The webhook cannot read what envFrom sets, and the variables that it sets under env win over the
// same variables there, so it names them.
func TestPodMutatorWarnsThatItsVariablesWinOverEnvFrom(t *testing.T) {
	envFrom := []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}}}}
	fa3Off := corev1.EnvVar{Name: "SGLANG_USE_SGL_FA3_KERNEL", Value: "0"}
	for name, test := range map[string]struct {
		envFrom []corev1.EnvFromSource
		env     []corev1.EnvVar
		noCache bool
		warning string
	}{
		"envFrom": {
			envFrom: envFrom,
			warning: `kernel cache: container "vllm" takes variables from envFrom, which the webhook cannot read; ` +
				`its CUDA_CACHE_PATH, TRITON_CACHE_DIR, TORCHINDUCTOR_CACHE_DIR, FLASHINFER_WORKSPACE_BASE, TILELANG_CACHE_DIR, CUTE_DSL_CACHE_DIR, CUDA_TILE_CACHE_DIR, ` +
				`FLASH_ATTENTION_CUTE_DSL_CACHE_DIR, FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED, HUMMING_CACHE_DIR, TRTLLM_DG_CACHE_DIR, ` +
				`B12X_COMPILE_CACHE_DIR, QUACK_CACHE_DIR, MINFER_FMHA_CACHE_DIR, MM_SPARSE_ATTN_AOT_CACHE, SGLANG_JIT_CACHE_DIR, SGLANG_CACHE_DIR ` +
				`under env win over the same variables there: set them, and SGLANG_CRASH_ON_JIT_COMPILE and SGLANG_USE_SGL_FA3_KERNEL, under env to choose their values`,
		},
		"envFrom, with SGLang's FA3 kernels off": {
			envFrom: envFrom,
			env:     []corev1.EnvVar{fa3Off},
			warning: `kernel cache: container "vllm" takes variables from envFrom, which the webhook cannot read; ` +
				`its CUDA_CACHE_PATH, TRITON_CACHE_DIR, TORCHINDUCTOR_CACHE_DIR, FLASHINFER_WORKSPACE_BASE, TILELANG_CACHE_DIR, CUTE_DSL_CACHE_DIR, CUDA_TILE_CACHE_DIR, ` +
				`FLASH_ATTENTION_CUTE_DSL_CACHE_DIR, FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED, HUMMING_CACHE_DIR, TRTLLM_DG_CACHE_DIR, ` +
				`B12X_COMPILE_CACHE_DIR, QUACK_CACHE_DIR, MINFER_FMHA_CACHE_DIR, MM_SPARSE_ATTN_AOT_CACHE, SGLANG_JIT_CACHE_DIR ` +
				`under env win over the same variables there: set them, and SGLANG_CRASH_ON_JIT_COMPILE, under env to choose their values`,
		},
		"no envFrom": {},
		// The webhook sets nothing in a Pod that neither mounts a cache nor captures.
		"envFrom, without a cache": {envFrom: envFrom, noCache: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			container := &fixture.pod.Spec.Containers[0]
			container.Env = append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}, test.env...)
			container.EnvFrom = test.envFrom
			mutator := fixture.mutator(t, enabledKernelCache)
			if !test.noCache {
				identified := fixture.pod.DeepCopy()
				identified.Namespace = "team"
				identified.Labels[constants.KernelCacheWorkloadLabelKey] = "vllm"
				identity, err := identityForPod(identified, "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders())
				require.NoError(t, err)
				cache := readyCache("captured", identity)
				cache.Spec.Artifact.CachePaths[0].ContainerName = ""
				cache.Spec.Artifact.CachePaths[0].ContainerPath = ""
				node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
				require.NoError(t, mutator.Client.Create(t.Context(), &cache))
				require.NoError(t, mutator.Client.Create(t.Context(), &node))
			}

			response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))

			require.True(t, response.Allowed, response.Result)
			require.Equal(t, !test.noCache, patchesSpec(response), "the Pod mounts the cache")
			if test.warning == "" {
				require.Empty(t, response.Warnings)
				return
			}
			require.Equal(t, []string{test.warning}, response.Warnings)
		})
	}
}

// A KernelCache that is being deleted may lose its image at any moment.
func TestPodMutatorSkipsACacheThatIsBeingDeleted(t *testing.T) {
	fixture, mutator := mountableFixture(t)
	cache := &v1alpha1.KernelCache{}
	require.NoError(t, mutator.Client.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: "captured"}, cache))
	cache.Finalizers = []string{constants.KernelCacheImageFinalizer}
	require.NoError(t, mutator.Client.Update(t.Context(), cache))
	require.NoError(t, mutator.Client.Delete(t.Context(), cache))

	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.False(t, patchesSpec(response))
}

// The kernel cache only saves time, so a Pod that cannot use it starts without it.
func TestPodMutatorAdmitsPodsThatCannotMountTheCache(t *testing.T) {
	tests := map[string]func(*corev1.PodSpec){
		"a volume at a parent of the cache path": func(spec *corev1.PodSpec) {
			spec.Volumes = []corev1.Volume{{Name: "home"}}
			spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "home", MountPath: "/cache"}}
		},
		"a volume inside the cache path": func(spec *corev1.PodSpec) {
			spec.Volumes = []corev1.Volume{{Name: "inner"}}
			spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "inner", MountPath: "/cache/vllm/inner"}}
		},
		"a read-only volume at the cache path": func(spec *corev1.PodSpec) {
			spec.Volumes = []corev1.Volume{{Name: "fixed"}}
			spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "fixed", MountPath: "/cache/vllm", ReadOnly: true}}
		},
		"a volume at the path the webhook uses": func(spec *corev1.PodSpec) {
			spec.Volumes = []corev1.Volume{{Name: "own"}}
			spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "own", MountPath: kernelCacheSourceMountPath + "/0"}}
		},
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			fixture, mutator := mountableFixture(t)
			change(&fixture.pod.Spec)
			response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
			require.True(t, response.Allowed, response.Result)
			require.False(t, patchesSpec(response), "the Pod spec must not be changed")
			require.Equal(t, "vllm", patchedLabel(response))
		})
	}
}

func TestPodMutatorAdmitsPodsWhenItCannotDecide(t *testing.T) {
	t.Run("invalid settings", func(t *testing.T) {
		fixture := newPodMutatorFixture()
		response := fixture.mutator(t, `{"enabled": true, "defaultMountType": "nope"}`).Handle(t.Context(), podCreateRequest(t, fixture.pod))
		require.True(t, response.Allowed, response.Result)
		require.Len(t, response.Warnings, 1)
		require.Contains(t, response.Warnings[0], "defaultMountType")
	})
	t.Run("the API cannot be read", func(t *testing.T) {
		fixture, mutator := mountableFixture(t)
		mutator.Reader = interceptor.NewClient(mutator.Client.(client.WithWatch), interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("timeout")
			},
		})
		response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
		require.True(t, response.Allowed, response.Result)
		require.Len(t, response.Warnings, 1)
		require.Contains(t, response.Warnings[0], "timeout")
		require.Equal(t, "vllm", patchedLabel(response))
	})
}

// A Deployment's name can be longer than a label's value. The API server refused its Pods.
func TestPodMutatorAdmitsPodsOfADeploymentWithALongName(t *testing.T) {
	cluster := newGPUCluster(t)
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 192)
	deployment := cluster.deployment.DeepCopy()
	deployment.ResourceVersion, deployment.Name = "", long
	require.NoError(t, cluster.mutator.Client.Create(t.Context(), deployment))
	replicaSet := &appsv1.ReplicaSet{}
	require.NoError(t, cluster.mutator.Client.Get(t.Context(), client.ObjectKeyFromObject(cluster.replicaSet), replicaSet))
	replicaSet.OwnerReferences[0].Name = long
	require.NoError(t, cluster.mutator.Client.Update(t.Context(), replicaSet))

	pod := cluster.admit(t)
	for key, value := range pod.Labels {
		require.Empty(t, validation.IsValidLabelValue(value), key)
	}
	require.Equal(t, long, workload.RecordedName(pod))
	require.True(t, hasCapturePlan(pod))
	pod.Namespace = "team"
	identity, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	require.Equal(t, long, identity.Factors[cacheidentity.WorkloadNameFactor])

	_, err = name.NewTag(capturePlan(t, pod).TargetImage, name.StrictValidation)
	require.NoError(t, err)
}

// Offline, vLLM keys the compiled kernels of a model ID by the path of its snapshot that the Hugging
// Face cache names as current. A newer snapshot makes the Pods compile again, and their cache no
// longer fits them, unless the model is pinned to a commit.
func TestPodMutatorWarnsAboutAnOfflineModelWithoutACommit(t *testing.T) {
	commit := strings.Repeat("0123456789", 4)
	offline := corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"}
	for name, test := range map[string]struct {
		command []string
		env     []corev1.EnvVar
		warning string
	}{
		"a model ID offline":         {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B"}, env: []corev1.EnvVar{offline}, warning: "HF_HUB_OFFLINE"},
		"transformers' offline mode": {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B"}, env: []corev1.EnvVar{{Name: "TRANSFORMERS_OFFLINE", Value: "TRUE"}}, warning: "TRANSFORMERS_OFFLINE"},
		"a branch":                   {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B", "--revision", "main"}, env: []corev1.EnvVar{offline}, warning: "HF_HUB_OFFLINE"},
		"a commit":                   {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B", "--revision", commit}, env: []corev1.EnvVar{offline}},
		"a local model":              {command: []string{"vllm", "serve", "/models/qwen3-0.6b"}, env: []corev1.EnvVar{offline}},
		"online":                     {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B"}},
		"offline mode off":           {command: []string{"vllm", "serve", "Qwen/Qwen3-0.6B"}, env: []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "0"}, {Name: "TRANSFORMERS_OFFLINE", Value: "1"}}},
		"SGLang":                     {command: []string{"python3", "-m", "sglang.launch_server", "--model-path", "Qwen/Qwen3-0.6B"}, env: []corev1.EnvVar{offline}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			fixture.pod.Spec.Containers[0].Command = test.command
			fixture.pod.Spec.Containers[0].Env = test.env
			response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), podCreateRequest(t, fixture.pod))
			require.True(t, response.Allowed, response.Result)
			if test.warning == "" {
				require.Empty(t, response.Warnings)
				return
			}
			require.Len(t, response.Warnings, 1)
			require.Contains(t, response.Warnings[0], test.warning)
			require.Contains(t, response.Warnings[0], "--revision <commit>")
			require.Equal(t, "vllm", patchedLabel(response), "the Pod keeps its kernel cache")
		})
	}
}

// A ReplicaSet creates the Pods of a Deployment, so the API server gives it their warnings. The
// webhook records them on the Deployment too, where its users look, with the ReplicaSet as the
// related object, since the Pod has no name yet. Each reason gets one event, which holds its
// warnings: the recorder keeps the first note of events that share their objects, reason and action.
func TestWarningsOfDeploymentPodsAreEventsOnIt(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
	fixture.pod.Spec.Containers[0].Command = []string{"vllm", "serve", "Qwen/Qwen3-0.6B"}
	fixture.pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "HF_HUB_OFFLINE", Value: "1"}}
	mutator := fixture.mutator(t, enabledKernelCache)
	recorder := &eventRecorder{}
	mutator.Recorder = recorder
	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Len(t, response.Warnings, 2)
	prefix := "Deployment team/vllm(deployment-uid) ReplicaSet team/vllm-669889f77f Warning "
	require.Equal(t, []string{
		prefix + "KernelCacheSkipped AdmitPod: Pod of ReplicaSet vllm-669889f77f: " + response.Warnings[1],
		prefix + "KernelCacheWarning AdmitPod: Pod of ReplicaSet vllm-669889f77f: " + response.Warnings[0],
	}, recorder.events)
	require.Contains(t, response.Warnings[1], "kernel cache capture skipped")

	// The warnings of one reason share its event.
	recorder.events = nil
	deployment := &workload.Workload{
		Kind: workload.KindDeployment, Name: "vllm", UID: "deployment-uid",
		CaptureOwner: metav1.OwnerReference{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "vllm-669889f77f", UID: "replicaset-uid"},
	}
	mutator.recordWarnings(podCreateRequest(t, fixture.pod), admittedPod{workload: deployment},
		[]string{"kernel cache skipped: one", "kernel cache mount skipped: two"})
	require.Equal(t, []string{prefix + "KernelCacheSkipped AdmitPod: Pod of ReplicaSet vllm-669889f77f: kernel cache skipped: one; kernel cache mount skipped: two"}, recorder.events)

	// A note longer than the API server takes is cut.
	recorder.events = nil
	long := strings.Repeat("x", 2000)
	mutator.recordWarnings(podCreateRequest(t, fixture.pod), admittedPod{workload: deployment},
		[]string{"kernel cache skipped: " + long, "kernel cache mount skipped: " + long})
	require.Len(t, recorder.events, 1)
	note := recorder.events[0][strings.Index(recorder.events[0], "AdmitPod: ")+len("AdmitPod: "):]
	require.Len(t, note, utils.MaxEventNote)
	require.True(t, strings.HasSuffix(note, "..."))
}

// A Pod gets the caches that kernelcache.runtimeCaches adds, and captures into them. A cache that was
// captured before the entry does not fit, since it lacks the folder, and one captured with it does.
func TestPodMutatorPointsTheAddedCachesIntoTheCachePath(t *testing.T) {
	const settings = `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {"endpoint": "registry.example"}, "runtimeCaches": %s}`
	entry := map[string]*kernelcacheutil.RuntimeCache{"newlib": {FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "1"}}}
	withEntry, problems := kernelcacheutil.ResolveCacheFolders(entry)
	require.Empty(t, problems)
	for name, test := range map[string]struct {
		configured string
		captured   []kernelcacheutil.CacheFolder
		mounts     bool
		added      bool
		warnings   []string
	}{
		"captured with the entry": {
			configured: `{"newlib": {"folderEnv": "NEWLIB_CACHE_DIR", "env": {"NEWLIB_CACHE": "1"}}}`,
			captured:   withEntry, mounts: true, added: true,
		},
		"captured before the entry": {
			configured: `{"newlib": {"folderEnv": "NEWLIB_CACHE_DIR", "env": {"NEWLIB_CACHE": "1"}}}`,
			captured:   kernelcacheutil.BuiltInCacheFolders(), added: true,
		},
		"captured before the entry was taken away": {configured: `{}`, captured: withEntry},
		// A wrong entry costs the Pod neither its cache nor the caches of the other entries.
		"next to a wrong entry": {
			configured: `{"home": {"folderEnv": "HOME"}, "newlib": {"folderEnv": "NEWLIB_CACHE_DIR", "env": {"NEWLIB_CACHE": "1"}}}`,
			captured:   withEntry, mounts: true, added: true,
			warnings: []string{"kernelcache.runtimeCaches.home has no effect: HOME cannot be set: it hides the models and tokens of Hugging Face from the runtime"},
		},
		"a wrong entry for a built-in cache": {
			configured: `{"triton": {"folderEnv": "HOME"}}`,
			captured:   kernelcacheutil.BuiltInCacheFolders(), mounts: true,
			warnings: []string{"kernelcache.runtimeCaches.triton has no effect: HOME cannot be set: it hides the models and tokens of Hugging Face from the runtime"},
		},
		"no entry": {configured: `{}`, captured: kernelcacheutil.BuiltInCacheFolders(), mounts: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			container := &fixture.pod.Spec.Containers[0]
			container.Env = []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}
			container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)}}}
			fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
			identified := fixture.pod.DeepCopy()
			identified.Namespace = "team"
			identified.Labels[constants.KernelCacheWorkloadLabelKey] = "vllm"
			identity, err := identityForPod(identified, "hf://Qwen/Qwen3-0.6B", test.captured)
			require.NoError(t, err)
			cache := readyCache("captured", identity)
			cache.Spec.Artifact.CachePaths[0].ContainerName = ""
			cache.Spec.Artifact.CachePaths[0].ContainerPath = ""
			node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
			mutator := fixture.mutator(t, fmt.Sprintf(settings, test.configured))
			require.NoError(t, mutator.Client.Create(t.Context(), &cache))
			require.NoError(t, mutator.Client.Create(t.Context(), &node))
			request := podCreateRequest(t, fixture.pod)

			response := mutator.Handle(t.Context(), request)
			require.Equal(t, test.warnings, response.Warnings)
			response.Warnings = nil
			pod := patchedPod(t, request, response)

			variables := map[string]string{}
			for _, variable := range pod.Spec.Containers[0].Env {
				variables[variable.Name] = variable.Value
			}
			require.Equal(t, "/cache/vllm/triton", variables["TRITON_CACHE_DIR"])
			if test.added {
				require.Equal(t, "/cache/vllm/newlib", variables["NEWLIB_CACHE_DIR"])
				require.Equal(t, "1", variables["NEWLIB_CACHE"])
			} else {
				require.NotContains(t, variables, "NEWLIB_CACHE_DIR")
				require.NotContains(t, variables, "NEWLIB_CACHE")
			}
			require.Equal(t, test.mounts, pod.Annotations[constants.KernelCacheUsageAnnotationKey] == "team/captured", "mounts the cache")
			require.Equal(t, !test.mounts, hasCapturePlan(pod), "captures")
		})
	}
}

// A wrong entry reaches the ConfigMap when Helm did not write it. An event on the workload says what is
// wrong with it, and with each other one.
func TestPodMutatorSaysWhichAddedCachesAreWrong(t *testing.T) {
	fixture := newPodMutatorFixture()
	mutator := fixture.mutator(t, `{"enabled": true, "runtimeCaches": {"sglang_jti": {"enabled": false}, "home": {"folderEnv": "HOME"}}}`)
	recorder := &eventRecorder{}
	mutator.Recorder = recorder
	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	warnings := []string{
		"kernelcache.runtimeCaches.home has no effect: HOME cannot be set: it hides the models and tokens of Hugging Face from the runtime",
		"kernelcache.runtimeCaches.sglang_jti has no effect: there is no built-in cache of this name, so folderEnv must name the variable that places the cache",
	}
	require.Equal(t, warnings, response.Warnings[:2])
	var events []string
	for _, event := range recorder.events {
		if strings.Contains(event, "Warning KernelCacheWarning ") {
			events = append(events, event)
		}
	}
	require.Len(t, events, 1)
	require.Contains(t, events[0], "Deployment")
	require.Contains(t, events[0], strings.Join(warnings, "; "))
}
