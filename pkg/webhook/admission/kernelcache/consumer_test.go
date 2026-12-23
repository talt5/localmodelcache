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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

func TestInjectKernelCacheMountResolvesOptionalContainerPath(t *testing.T) {
	tests := []struct {
		name          string
		requestedPath string
		env           []corev1.EnvVar
		mountType     v1alpha1.KernelCacheMountType
		wantPath      string
	}{
		{
			name:          "preserves explicit path",
			requestedPath: "/explicit/cache",
			mountType:     v1alpha1.KernelCacheMountTypeOCI,
			wantPath:      "/explicit/cache",
		},
		{
			// vLLM reads its cache where its own VLLM_CACHE_ROOT points, whatever the producer used.
			name:          "follows the consumer's VLLM_CACHE_ROOT over the recorded path",
			requestedPath: "/explicit/cache",
			env:           []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
			mountType:     v1alpha1.KernelCacheMountTypeOCI,
			wantPath:      "/runtime/cache",
		},
		{
			name:      "uses runtime environment",
			env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
			mountType: v1alpha1.KernelCacheMountTypeOCI,
			wantPath:  "/runtime/cache",
		},
		{
			name:      "uses fallback",
			mountType: "",
			wantPath:  "/var/cache/vllm",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{
					Name: "vllm",
					Env:  test.env,
				}}},
			}
			cache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: "manual-cache", Namespace: "team"},
				Spec: v1alpha1.KernelCacheSpec{
					MountType: test.mountType,
					Artifact: v1alpha1.KernelCacheArtifact{
						ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						CachePaths: []v1alpha1.KernelCachePath{{
							ContainerPath: test.requestedPath,
							OCIPath:       "io.vllm.cache",
						}},
					},
				},
			}

			err := injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{})
			require.NoError(t, err)
			require.Contains(t, pod.Spec.Containers[0].VolumeMounts, corev1.VolumeMount{
				Name:      "kernel-cache-runtime-0",
				MountPath: test.wantPath,
			})
			require.Len(t, pod.Spec.InitContainers, 1)
			require.Contains(t, pod.Spec.InitContainers[0].Args, test.wantPath)
		})
	}
}

// A namespace with a ResourceQuota refuses Pods with a container that sets no requests or limits,
// and a strict LimitRange refuses one that sets too little.
func TestInjectKernelCacheMountGivesTheLinkerTheResourcesOfTheRuntime(t *testing.T) {
	resources := corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("8Gi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("8Gi")},
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Resources: resources}}},
	}
	cache := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{
			ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			CachePaths:     []v1alpha1.KernelCachePath{{OCIPath: "io.vllm.cache"}},
		}},
	}

	require.NoError(t, injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{}))
	require.Equal(t, resources, pod.Spec.InitContainers[0].Resources, "a Guaranteed Pod stays Guaranteed")
}

// vLLM derives its cache from HOME unless VLLM_CACHE_ROOT is set, and the image or platform
// sets HOME (OpenShift runs images with HOME=/). The mount pins vLLM to the mounted path, and the
// other caches of the runtime into it.
func TestInjectKernelCacheMountPinsVLLMCacheRoot(t *testing.T) {
	tests := []struct {
		name      string
		env       []corev1.EnvVar
		cachePath v1alpha1.KernelCachePath
		wantEnv   []corev1.EnvVar
	}{
		{
			name:      "sets the default path",
			cachePath: v1alpha1.KernelCachePath{OCIPath: "io.vllm.cache"},
			wantEnv:   append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/var/cache/vllm"}}, runtimeCacheEnv("/var/cache/vllm")...),
		},
		{
			name:      "keeps the runtime's own value",
			env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
			cachePath: v1alpha1.KernelCachePath{OCIPath: "io.vllm.cache"},
			wantEnv:   append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}}, runtimeCacheEnv("/runtime/cache")...),
		},
		{
			// The cache was captured at another path; it loads where this runtime's vLLM looks, and
			// so do the other caches in it.
			name:      "follows the runtime's VLLM_CACHE_ROOT over the recorded path",
			env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
			cachePath: v1alpha1.KernelCachePath{ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"},
			wantEnv:   append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}}, runtimeCacheEnv("/runtime/cache")...),
		},
		{
			name:      "leaves a Triton cache alone",
			cachePath: v1alpha1.KernelCachePath{ContainerPath: "/cache/triton", OCIPath: "io.triton.cache"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Env: test.env}}},
			}
			cache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: "manual-cache", Namespace: "team"},
				Spec: v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{
					ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					CachePaths:     []v1alpha1.KernelCachePath{test.cachePath},
				}},
			}

			require.NoError(t, injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{}))
			require.Equal(t, test.wantEnv, pod.Spec.Containers[0].Env)
		})
	}
}

func TestInjectKernelCacheMountRejectsUnresolvedEnvironment(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "vllm",
			Env: []corev1.EnvVar{{
				Name:      "VLLM_CACHE_ROOT",
				ValueFrom: &corev1.EnvVarSource{},
			}},
		}}},
	}
	cache := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{
			MountType: v1alpha1.KernelCacheMountTypeOCI,
			Artifact: v1alpha1.KernelCacheArtifact{
				ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				CachePaths:     []v1alpha1.KernelCachePath{{OCIPath: "io.vllm.cache"}},
			},
		},
	}

	err := injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{})
	require.ErrorContains(t, err, "VLLM_CACHE_ROOT uses valueFrom")
}

// The runtime's volume at the cache path gets the cache, however the path is spelled.
func TestCacheTargetIsTheRuntimesVolume(t *testing.T) {
	podSpec := &corev1.PodSpec{Volumes: []corev1.Volume{{Name: "cache", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}}
	container := &corev1.Container{Name: "vllm", VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/var/cache/vllm/"}}}
	mount, err := ensureKernelCacheTargetMount(podSpec, container, v1alpha1.KernelCachePath{ContainerPath: "/var/cache/vllm"})
	require.NoError(t, err)
	require.Equal(t, "cache", mount.Name)
	require.Len(t, podSpec.Volumes, 1)
	require.Len(t, container.VolumeMounts, 1)
}

// runtimeCacheEnv is the environment that the webhook adds, after VLLM_CACHE_ROOT, for the
// runtime's other caches in a vLLM cache path.
func runtimeCacheEnv(root string) []corev1.EnvVar {
	return []corev1.EnvVar{
		{Name: "CUDA_CACHE_PATH", Value: root + "/nv"},
		{Name: "TRITON_CACHE_DIR", Value: root + "/triton"},
		{Name: "TORCHINDUCTOR_CACHE_DIR", Value: root + "/inductor"},
		{Name: "FLASHINFER_WORKSPACE_BASE", Value: root + "/flashinfer"},
		{Name: "TILELANG_CACHE_DIR", Value: root + "/tilelang"},
		{Name: "CUTE_DSL_CACHE_DIR", Value: root + "/cutedsl"},
		{Name: "CUDA_TILE_CACHE_DIR", Value: root + "/cutile"},
		{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: root + "/flashattention"},
		{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED", Value: "1"},
		{Name: "HUMMING_CACHE_DIR", Value: root + "/humming"},
		{Name: "TRTLLM_DG_CACHE_DIR", Value: root + "/trtllm_dg"},
		{Name: "B12X_COMPILE_CACHE_DIR", Value: root + "/b12x"},
		{Name: "QUACK_CACHE_DIR", Value: root + "/quack"},
		{Name: "MINFER_FMHA_CACHE_DIR", Value: root + "/minfer_fmha"},
		{Name: "MM_SPARSE_ATTN_AOT_CACHE", Value: root + "/minfer_mm_sparse_attn"},
		{Name: "SGLANG_JIT_CACHE_DIR", Value: root + "/sglang_jit"},
		{Name: "SGLANG_CACHE_DIR", Value: root + "/sglang"},
	}
}
