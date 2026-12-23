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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	kernelcachetypes "github.com/talt5/localmodelcache/pkg/kernelcache/types"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// Selects a workload-specific cache before a compatibility-only cache.
func TestSelectKernelCacheWorkloadMatch(t *testing.T) {
	digestImage := "registry.example/vllm@sha256:" + strings.Repeat("b", 64)
	pod := selectionPod(digestImage)
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)

	workloadCache := readyCache("workload", requested)
	compatibleFactors := requestedFactors(requested)
	compatibleFactors.WorkloadName = "other"
	compatibleFactors.CommandHash = "sha256:" + strings.Repeat("e", 64)
	compatibleFactors.ArgsHash = "sha256:" + strings.Repeat("f", 64)
	compatibleIdentity := requireFullIdentity(t, compatibleFactors)
	compatibleCache := readyCache("compatible", compatibleIdentity)

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	node := kernelCacheNode("node-a", workloadCache, v1alpha1.KernelCacheNodePreparationStateReady)
	node.Status.CacheStatus[compatibleCache.Namespace+"/"+compatibleCache.Name] = kernelCacheNodeInfo(compatibleCache, v1alpha1.KernelCacheNodePreparationStateReady)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &compatibleCache, &workloadCache).Build()}

	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, workloadCache.Name, selection.cache.Name)
}

func TestSelectKernelCacheSkipsPodWithoutModelSource(t *testing.T) {
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	mutator := &PodMutator{Client: fake.NewClientBuilder().Build()}

	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, selection)
}

// Requires matching compatibility settings for a workload footprint match.
func TestWorkloadMatchRequiresCompatibility(t *testing.T) {
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	requested := requireFullIdentity(t, cacheidentity.KernelCacheIdentityFactors{
		Namespace:    pod.Namespace,
		WorkloadKind: workload.KindDeployment,
		WorkloadName: "first",
		RuntimeImage: pod.Spec.Containers[0].Image,
		ModelURIHash: "sha256:" + strings.Repeat("a", 64),
		RuntimeConfigFactors: map[string]string{
			cacheidentity.TensorParallelSizeFactor: "2",
			cacheidentity.DTypeFactor:              "bfloat16",
		},
	})

	changed := requestedFactors(requested)
	changed.RuntimeConfigFactors = map[string]string{
		cacheidentity.TensorParallelSizeFactor: "2",
		cacheidentity.DTypeFactor:              "float16",
	}
	cache := readyCache("same-workload-but-incompatible", requireFullIdentity(t, changed))

	candidate := kernelCacheNodeCandidate{
		ref:   v1alpha1.NamespacedName{Namespace: cache.Namespace, Name: cache.Name},
		infos: []v1alpha1.KernelCacheNodeCacheInfo{kernelCacheNodeInfo(cache, v1alpha1.KernelCacheNodePreparationStateReady)},
	}
	require.False(t, candidateMatchesWorkload(requested, candidate))
}

// Treats workload kind differences as compatibility-only differences.
func TestWorkloadKindIsNotExactMatch(t *testing.T) {
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	requested := requireFullIdentity(t, cacheidentity.KernelCacheIdentityFactors{
		Namespace:    pod.Namespace,
		WorkloadKind: workload.KindDeployment,
		WorkloadName: "first",
		RuntimeImage: pod.Spec.Containers[0].Image,
		ModelURIHash: "sha256:" + strings.Repeat("a", 64),
		RuntimeConfigFactors: map[string]string{
			cacheidentity.TensorParallelSizeFactor: "2",
		},
	})

	otherKind := requestedFactors(requested)
	otherKind.WorkloadKind = "StatefulSet"
	candidate := readyCache("other-kind", requireFullIdentity(t, otherKind))
	nodeCandidate := kernelCacheNodeCandidate{
		ref:   v1alpha1.NamespacedName{Namespace: candidate.Namespace, Name: candidate.Name},
		infos: []v1alpha1.KernelCacheNodeCacheInfo{kernelCacheNodeInfo(candidate, v1alpha1.KernelCacheNodePreparationStateReady)},
	}
	require.False(t, candidateMatchesWorkload(requested, nodeCandidate))
	require.True(t, candidateMatchesCompatibility(requested, nodeCandidate))
}

// Uses a Ready KCN footprint without consulting KernelCacheCapture.
func TestSelectKernelCacheUsesReadyNode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("matching", requested)
	readyNode := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	preparingNode := kernelCacheNode("node-b", cache, v1alpha1.KernelCacheNodePreparationStatePending)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&readyNode, &preparingNode, &cache).Build()}

	config := &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}}
	selection, found, err := findOneSelection(t, mutator, pod, config)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, cache.Name, selection.cache.Name)
}

func TestSelectKernelCacheRequiresSuccessfulArtifactVerification(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("verified", requested)
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	config := &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{
		Mode: string(kernelcachetypes.ModeCert),
	}}

	cache.Status.Verification = &v1alpha1.KernelCacheVerificationStatus{
		Mode:  string(kernelcachetypes.ModeCert),
		State: v1alpha1.KernelCacheArtifactSecurityStateFailed,
	}
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &cache).Build()}
	selection, found, err := findOneSelection(t, mutator, pod, config)
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, selection)

	cache.Status.Verification = &v1alpha1.KernelCacheVerificationStatus{
		Mode:     string(kernelcachetypes.ModeCert),
		State:    v1alpha1.KernelCacheArtifactSecurityStateSucceeded,
		Verified: true,
	}
	mutator = &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &cache).Build()}
	selection, found, err = findOneSelection(t, mutator, pod, config)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, cache.Name, selection.cache.Name)
}

// Requires exact compatibility before mounting a cache.
func TestSelectKernelCacheRequiresExactCompatibility(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*cacheidentity.KernelCacheIdentityFactors)
	}{
		{
			name: "different model",
			mutate: func(factors *cacheidentity.KernelCacheIdentityFactors) {
				factors.ModelURIHash = "sha256:" + strings.Repeat("c", 64)
			},
		},
		{
			name: "different runtime image",
			mutate: func(factors *cacheidentity.KernelCacheIdentityFactors) {
				factors.RuntimeImage = "registry.example/vllm@sha256:" + strings.Repeat("c", 64)
			},
		},
		{
			name: "different runtime option",
			mutate: func(factors *cacheidentity.KernelCacheIdentityFactors) {
				factors.RuntimeConfigFactors[cacheidentity.DTypeFactor] = "float16"
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
			pod.Annotations = map[string]string{
				constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
			}
			pod.Spec.Containers[0].Command = []string{"vllm", "--dtype", "bfloat16", "--max-model-len", "4096", "--tensor-parallel-size", "2"}
			requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
			require.NoError(t, err)

			candidateFactors := requestedFactors(requested)
			test.mutate(&candidateFactors)
			candidate := readyCache("incompatible", requireFullIdentity(t, candidateFactors))
			node := kernelCacheNode("node-a", candidate, v1alpha1.KernelCacheNodePreparationStateReady)
			mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &candidate).Build()}

			selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
			require.NoError(t, err)
			require.False(t, found)
			require.Nil(t, selection)
		})
	}
}

// Reuses a compatibility-matched cache from another workload in the same namespace.
func TestSelectKernelCacheUsesCompatibilityMatchAcrossWorkloads(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	candidateFactors := requestedFactors(requested)
	candidateFactors.WorkloadName = "other"
	candidateFactors.CommandHash = "sha256:" + strings.Repeat("e", 64)
	candidateFactors.ArgsHash = "sha256:" + strings.Repeat("f", 64)
	candidate := readyCache("compatible", requireFullIdentity(t, candidateFactors))
	node := kernelCacheNode("node-a", candidate, v1alpha1.KernelCacheNodePreparationStateReady)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &candidate).Build()}

	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, candidate.Name, selection.cache.Name)
}

// Ignores node-local cache entries that are not Ready.
func TestSelectKernelCacheIgnoresUnreadyNode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("preparing", requested)
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStatePending)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &cache).Build()}

	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.False(t, found)
	require.Nil(t, selection)
}

func TestSelectKernelCacheUsesCompatibilityForVersionTag(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	pod := selectionPod("registry.example/vllm:v0.10")
	pod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("matching", requested)
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &cache).Build()}

	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, cache.Name, selection.cache.Name)
}

// Two Deployments serving the same model on the same runtime share the compatibility
// footprint but not the workload footprint.
func TestIdentityForPodIncludesWorkloadName(t *testing.T) {
	firstPod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	firstPod.Annotations = map[string]string{
		constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
	}
	firstIdentity, err := identityForPod(firstPod, firstPod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)

	secondPod := firstPod.DeepCopy()
	secondPod.Labels = map[string]string{constants.KernelCacheWorkloadLabelKey: "second"}
	secondPod.Annotations[constants.KernelCacheContainerAnnotationKey] = "vllm"
	secondPod.Spec.Containers = append(secondPod.Spec.Containers, corev1.Container{
		Name:  "proxy",
		Image: "registry.example/proxy:latest",
	})
	secondIdentity, err := identityForPod(secondPod, secondPod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)

	require.Equal(t, workload.KindDeployment, firstIdentity.Factors[cacheidentity.WorkloadKindFactor])
	require.Equal(t, "registry.example/vllm@sha256:"+strings.Repeat("b", 64), secondIdentity.Factors[cacheidentity.RuntimeImageFactor])
	require.NotEqual(t, firstIdentity.Footprints.WorkloadFootprint, secondIdentity.Footprints.WorkloadFootprint)
	require.Equal(t, firstIdentity.Footprints.CompatibilityFootprint, secondIdentity.Footprints.CompatibilityFootprint)
}

func TestIdentityForPodRequiresContainerAnnotationForSeveralContainers(t *testing.T) {
	pod := selectionPod("registry.example/vllm:v0.10")
	pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{Name: "proxy", Image: "registry.example/proxy:latest"})
	_, err := identityForPod(pod, "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders())
	require.ErrorContains(t, err, constants.KernelCacheContainerAnnotationKey)
}

func TestCacheMountProblemResolvesOptionalContainerPath(t *testing.T) {
	pod := selectionPod("registry.example/vllm:v0.10")
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}}
	cache := readyCache("manual", v1alpha1.KernelCacheIdentity{})
	cache.Spec.Artifact.CachePaths[0].ContainerName = ""
	cache.Spec.Artifact.CachePaths[0].ContainerPath = ""

	require.NoError(t, cacheMountProblem(&cache, pod, &kernelcacheconfig.KernelCacheConfig{}))

	pod.Spec.Containers[0].Env[0] = corev1.EnvVar{
		Name:      "VLLM_CACHE_ROOT",
		ValueFrom: &corev1.EnvVarSource{},
	}
	require.Error(t, cacheMountProblem(&cache, pod, &kernelcacheconfig.KernelCacheConfig{}))
}

// A PersistentVolumeClaim at the cache path outlives the Pod, so the cache is not linked into it.
// The Pod's creator learns why, instead of the Pod starting without its cache in silence.
func TestSelectKernelCacheReportsCacheThatCannotBeMounted(t *testing.T) {
	pod := selectionPod("registry.example/vllm@sha256:" + strings.Repeat("b", 64))
	pod.Annotations = map[string]string{constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B"}
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("workload", requested)
	pod.Spec.Volumes = []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "cache"},
	}}}
	pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: "cache", MountPath: cache.Spec.Artifact.CachePaths[0].ContainerPath}}

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(&node, &cache).Build()}
	config := &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}}

	_, found, err := findOneSelection(t, mutator, pod, config)
	require.ErrorContains(t, err, "not an emptyDir")
	require.False(t, found)

	pod.Spec.Volumes[0].VolumeSource = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	selection, found, err := findOneSelection(t, mutator, pod, config)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, cache.Name, selection.cache.Name)
}

// findOneSelection returns the cache that is mounted into a Pod when all caches are for the same
// GPU model.
func findOneSelection(t *testing.T, mutator *PodMutator, pod *corev1.Pod, cfg *kernelcacheconfig.KernelCacheConfig) (*kernelCacheSelection, bool, error) {
	t.Helper()
	selections, err := mutator.findKernelCacheSelectionsWithConfig(t.Context(), pod, cfg, podGPUs{})
	if len(selections) == 0 {
		return nil, false, err
	}
	require.Len(t, selections, 1)
	return &selections[0], true, err
}

func selectionPod(image string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "team", Labels: map[string]string{constants.KernelCacheWorkloadLabelKey: "first"}},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Image: image}}},
	}
}

func requireIdentity(t *testing.T, namespace, workloadName, image, modelHash string) v1alpha1.KernelCacheIdentity {
	t.Helper()
	return requireFullIdentity(t, cacheidentity.KernelCacheIdentityFactors{
		Namespace: namespace, WorkloadKind: workload.KindDeployment, WorkloadName: workloadName,
		RuntimeImage: image, ModelURIHash: modelHash,
	})
}

func requireFullIdentity(t *testing.T, factors cacheidentity.KernelCacheIdentityFactors) v1alpha1.KernelCacheIdentity {
	t.Helper()
	result, err := cacheidentity.Build(factors)
	require.NoError(t, err)
	return result
}

func requestedFactors(identity v1alpha1.KernelCacheIdentity) cacheidentity.KernelCacheIdentityFactors {
	return cacheidentity.KernelCacheIdentityFactors{
		Namespace:            identity.Factors[cacheidentity.NamespaceFactor],
		WorkloadKind:         identity.Factors[cacheidentity.WorkloadKindFactor],
		WorkloadName:         identity.Factors[cacheidentity.WorkloadNameFactor],
		RuntimeImage:         identity.Factors[cacheidentity.RuntimeImageFactor],
		ModelURIHash:         identity.Factors[cacheidentity.ModelURIHashFactor],
		CommandHash:          identity.Factors[cacheidentity.CommandHashFactor],
		ArgsHash:             identity.Factors[cacheidentity.ArgsHashFactor],
		RuntimeArgsHash:      identity.Factors[cacheidentity.RuntimeArgsHashFactor],
		RuntimeEnvHash:       identity.Factors[cacheidentity.RuntimeEnvHashFactor],
		RuntimeConfigFactors: runtimeConfigFactors(identity.Factors),
	}
}

func runtimeConfigFactors(factors map[string]string) map[string]string {
	runtime := make(map[string]string)
	for key, value := range factors {
		switch key {
		case cacheidentity.NamespaceFactor,
			cacheidentity.WorkloadKindFactor,
			cacheidentity.WorkloadNameFactor,
			cacheidentity.RuntimeImageFactor,
			cacheidentity.ModelURIHashFactor,
			cacheidentity.CommandHashFactor,
			cacheidentity.ArgsHashFactor:
			continue
		}
		runtime[key] = value
	}
	return runtime
}

func readyCache(name string, cacheIdentity v1alpha1.KernelCacheIdentity) v1alpha1.KernelCache {
	return v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{
			MountType: v1alpha1.KernelCacheMountTypeOCI,
			Artifact: v1alpha1.KernelCacheArtifact{
				ImageReference: "registry.example/cache@sha256:" + strings.Repeat("d", 64),
				CachePaths:     []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/cache", OCIPath: "io.vllm.cache"}},
				Identity:       cacheIdentity,
				CPUModel:       testCPU,
			},
		},
		Status: v1alpha1.KernelCacheStatus{State: v1alpha1.KernelCacheStateReady},
	}
}

func kernelCacheNode(name string, cache v1alpha1.KernelCache, state v1alpha1.KernelCacheNodePreparationState) v1alpha1.KernelCacheNode {
	return v1alpha1.KernelCacheNode{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: v1alpha1.KernelCacheNodeStatus{CPUModels: []string{testCPU}, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{
			cache.Namespace + "/" + cache.Name: kernelCacheNodeInfo(cache, state),
		}},
	}
}

func kernelCacheNodeInfo(cache v1alpha1.KernelCache, state v1alpha1.KernelCacheNodePreparationState) v1alpha1.KernelCacheNodeCacheInfo {
	return v1alpha1.KernelCacheNodeCacheInfo{
		KernelCacheRef: v1alpha1.NamespacedName{Namespace: cache.Namespace, Name: cache.Name},
		ImageReference: cache.Spec.Artifact.ImageReference,
		Footprints:     cache.Spec.Artifact.Identity.Footprints,
		State:          state,
	}
}
