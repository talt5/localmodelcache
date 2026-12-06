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
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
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

// A namespace with a ResourceQuota refuses Pods with a container that sets no requests or limits.
func TestInjectKernelCacheMountSetsLinkerResources(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm"}}},
	}
	cache := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{
			ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			CachePaths:     []v1alpha1.KernelCachePath{{OCIPath: "io.vllm.cache"}},
		}},
	}

	require.NoError(t, injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{}))
	linker := pod.Spec.InitContainers[0]
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
		require.Contains(t, linker.Resources.Requests, name)
		require.Contains(t, linker.Resources.Limits, name)
	}
}

// vLLM derives its cache from HOME unless VLLM_CACHE_ROOT is set, and the image or platform
// sets HOME (OpenShift runs images with HOME=/). The mount pins vLLM to the mounted path.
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
			wantEnv:   []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/var/cache/vllm"}},
		},
		{
			name:      "keeps the runtime's own value",
			env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
			cachePath: v1alpha1.KernelCachePath{OCIPath: "io.vllm.cache"},
			wantEnv:   []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/runtime/cache"}},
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

// A node reboot runs the init containers again, over the links of the first run.
func TestKernelCacheLinkerCanRunAgain(t *testing.T) {
	if output, err := exec.CommandContext(t.Context(), "cp", "--version").CombinedOutput(); err != nil || !strings.Contains(string(output), "GNU") {
		t.Skip("the linker image has GNU cp")
	}
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch", "rank_0"), 0o750))
	model := append([]byte("captured"), make([]byte, 2<<20)...)
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch", "rank_0", "model"), model, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch", "rank_0", "index"), []byte("captured"), 0o400))
	link := func() {
		t.Helper()
		output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", kernelCacheLinkerScript, kernelCacheLinkerName, source, target).CombinedOutput() // #nosec G204 -- fixed script
		require.NoError(t, err, string(output))
	}
	link()
	// What the runtime adds stays.
	require.NoError(t, os.WriteFile(filepath.Join(target, "torch", "new"), []byte("compiled"), 0o600))
	link()

	content, err := os.ReadFile(filepath.Join(target, "torch", "rank_0", "model")) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.Equal(t, model, content)
	destination, err := os.Readlink(filepath.Join(target, "torch", "rank_0", "model"))
	require.NoError(t, err, "large cache files stay linked")
	require.Equal(t, filepath.Join(source, "torch", "rank_0", "model"), filepath.Clean(destination))
	require.FileExists(t, filepath.Join(target, "torch", "new"))
	requireWritableCopy(t, filepath.Join(target, "torch", "rank_0", "index"))
}

// requireWritableCopy checks that a small cache file is a copy that the runtime can rewrite in
// place, as vLLM does with the index of its compiled graphs.
func requireWritableCopy(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "small cache files are copied")
	content, err := os.ReadFile(path) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.Equal(t, "captured", string(content))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0) // #nosec G304 -- test directory
	require.NoError(t, err, "the runtime can rewrite small cache files")
	require.NoError(t, file.Close())
}

// Inductor opens the lock files it captured for writing. Links to them would point into the
// read-only image volume and fail with EROFS, so the linker leaves them out.
func TestKernelCacheLinkerSkipsLockFiles(t *testing.T) {
	if output, err := exec.CommandContext(t.Context(), "cp", "--version").CombinedOutput(); err != nil || !strings.Contains(string(output), "GNU") {
		t.Skip("the linker image has GNU cp")
	}
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "inductor", "locks"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(source, "inductor", "locks", "kernel.lock"), nil, 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(source, "inductor", "kernel.py"), []byte("captured"), 0o400))
	link := func() {
		t.Helper()
		output, err := exec.CommandContext(t.Context(), "/bin/sh", "-c", kernelCacheLinkerScript, kernelCacheLinkerName, source, target).CombinedOutput() // #nosec G204 -- fixed script
		require.NoError(t, err, string(output))
	}
	link()

	require.NoFileExists(t, filepath.Join(target, "inductor", "locks", "kernel.lock"))
	require.DirExists(t, filepath.Join(target, "inductor", "locks"))
	requireWritableCopy(t, filepath.Join(target, "inductor", "kernel.py"))
	lock, err := os.OpenFile(filepath.Join(target, "inductor", "locks", "kernel.lock"), os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.NoError(t, lock.Close())

	// A node reboot runs the linker again. Lock files are made on demand, so it may drop the
	// runtime's own, but it never leaves a link into the source.
	link()
	_, err = os.Readlink(filepath.Join(target, "inductor", "locks", "kernel.lock"))
	require.Error(t, err)
}
