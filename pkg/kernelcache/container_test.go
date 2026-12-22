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
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestResolveRuntimeContainerName(t *testing.T) {
	tests := []struct {
		name        string
		containers  []corev1.Container
		requested   string
		want        string
		wantFailure bool
	}{
		{
			name:       "uses explicit container override",
			containers: []corev1.Container{{Name: "custom-runtime"}},
			requested:  "custom-runtime",
			want:       "custom-runtime",
		},
		{
			name:       "defaults to the only container",
			containers: []corev1.Container{{Name: "vllm"}},
			want:       "vllm",
		},
		{
			name:       "ignores the capture sidecar",
			containers: []corev1.Container{{Name: "vllm"}, {Name: MCVContainerName}},
			want:       "vllm",
		},
		{
			name:        "rejects missing explicit container",
			containers:  []corev1.Container{{Name: "vllm"}},
			requested:   "custom-runtime",
			wantFailure: true,
		},
		{
			name:        "rejects several containers without an explicit name",
			containers:  []corev1.Container{{Name: "vllm"}, {Name: "proxy"}},
			wantFailure: true,
		},
		{
			name:        "rejects a pod with only the sidecar",
			containers:  []corev1.Container{{Name: MCVContainerName}},
			wantFailure: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveRuntimeContainerName(test.containers, test.requested)
			if test.wantFailure {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestResolveContainerPath(t *testing.T) {
	tests := []struct {
		name        string
		container   corev1.Container
		requested   string
		want        string
		wantFailure bool
	}{
		{
			name:      "uses explicit path",
			container: corev1.Container{Env: []corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/env/cache"}}},
			requested: "/explicit/cache",
			want:      "/explicit/cache",
		},
		{
			name:      "uses runtime environment",
			container: corev1.Container{Env: []corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/env/cache"}}},
			want:      "/env/cache",
		},
		{
			// The runtime gets the last one, and would write beside a mount at the first.
			name:      "uses the last of two variables",
			container: corev1.Container{Env: []corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/first"}, {Name: vllmCacheRootEnv, Value: "/env/cache"}}},
			want:      "/env/cache",
		},
		{
			name: "uses fallback",
			want: defaultVLLMCachePath,
		},
		{
			name: "rejects valueFrom",
			container: corev1.Container{Env: []corev1.EnvVar{{
				Name:      vllmCacheRootEnv,
				ValueFrom: &corev1.EnvVarSource{},
			}}},
			wantFailure: true,
		},
		{
			name:        "rejects empty environment value",
			container:   corev1.Container{Env: []corev1.EnvVar{{Name: vllmCacheRootEnv}}},
			wantFailure: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveContainerPath(&test.container, test.requested)
			if test.wantFailure {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

func TestResolveContainerPathRejectsNilContainer(t *testing.T) {
	_, err := ResolveContainerPath(nil, "")
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestResolveOCIPath(t *testing.T) {
	tests := []struct {
		name        string
		requested   string
		want        string
		wantFailure bool
	}{
		{name: "uses vllm default", want: "io.vllm.cache"},
		{name: "accepts vllm path", requested: "io.vllm.cache", want: "io.vllm.cache"},
		{name: "accepts triton path", requested: tritonOCIPath, want: tritonOCIPath},
		{name: "rejects unsupported path", requested: "custom/cache", wantFailure: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveOCIPath(test.requested)
			if test.wantFailure {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}

// The webhook points each cache of the runtime into the cache path, so that the capture takes it,
// unless the container chose a place for it itself.
func TestPinCacheEnvironment(t *testing.T) {
	defaults := func(root string) []corev1.EnvVar {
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
	without := func(env []corev1.EnvVar, name string) []corev1.EnvVar {
		var kept []corev1.EnvVar
		for _, variable := range env {
			if variable.Name != name {
				kept = append(kept, variable)
			}
		}
		return kept
	}
	valueFrom := &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}, Key: "cuda"}}
	tests := []struct {
		name          string
		env           []corev1.EnvVar
		ociPath       string
		containerPath string
		want          []corev1.EnvVar
	}{
		{
			name:          "sets every cache under the default path",
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want:          append([]corev1.EnvVar{{Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}}, defaults(defaultVLLMCachePath)...),
		},
		{
			name:          "follows the runtime's own cache path",
			env:           []corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/runtime/cache"}},
			ociPath:       defaultOCIPath,
			containerPath: "/runtime/cache",
			want:          append([]corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/runtime/cache"}}, defaults("/runtime/cache")...),
		},
		{
			// VLLM_CACHE_ROOT keeps the path as written, as before; the folders in it are clean.
			name:          "cleans a trailing slash",
			ociPath:       defaultOCIPath,
			containerPath: "/var/cache/vllm/",
			want:          append([]corev1.EnvVar{{Name: vllmCacheRootEnv, Value: "/var/cache/vllm/"}}, defaults("/var/cache/vllm")...),
		},
		{
			name:          "keeps a cache that the runtime puts elsewhere",
			env:           []corev1.EnvVar{{Name: "CUDA_CACHE_PATH", Value: "/elsewhere/nv"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "CUDA_CACHE_PATH", Value: "/elsewhere/nv"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "CUDA_CACHE_PATH")...),
		},
		{
			// An empty value means something to some runtimes, such as no persistent cache.
			name:          "keeps an empty value",
			env:           []corev1.EnvVar{{Name: "SGLANG_CACHE_DIR"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "SGLANG_CACHE_DIR"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "SGLANG_CACHE_DIR")...),
		},
		{
			name:          "keeps a value from elsewhere",
			env:           []corev1.EnvVar{{Name: "CUDA_CACHE_PATH", ValueFrom: valueFrom}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "CUDA_CACHE_PATH", ValueFrom: valueFrom}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "CUDA_CACHE_PATH")...),
		},
		{
			name: "keeps every value that the runtime sets",
			env: []corev1.EnvVar{
				{Name: vllmCacheRootEnv, Value: "/a"},
				{Name: "CUDA_CACHE_PATH", Value: "/b"},
				{Name: "TRITON_CACHE_DIR", Value: "/c"},
				{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/d"},
				{Name: "FLASHINFER_WORKSPACE_BASE", Value: "/e"},
				{Name: "TILELANG_CACHE_DIR", Value: "/g"},
				{Name: "CUTE_DSL_CACHE_DIR", Value: "/h"},
				{Name: "CUDA_TILE_CACHE_DIR", Value: "/i"},
				{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: "/p"},
				{Name: "HUMMING_CACHE_DIR", Value: "/q"},
				{Name: "TRTLLM_DG_CACHE_DIR", Value: "/o"},
				{Name: "B12X_COMPILE_CACHE_DIR", Value: "/j"},
				{Name: "QUACK_CACHE_DIR", Value: "/k"},
				{Name: "MINFER_FMHA_CACHE_DIR", Value: "/l"},
				{Name: "MM_SPARSE_ATTN_AOT_CACHE", Value: "/m"},
				{Name: "SGLANG_JIT_CACHE_DIR", Value: "/n"},
				{Name: "SGLANG_CACHE_DIR", Value: "/f"},
			},
			ociPath:       defaultOCIPath,
			containerPath: "/a",
			want: []corev1.EnvVar{
				{Name: vllmCacheRootEnv, Value: "/a"},
				{Name: "CUDA_CACHE_PATH", Value: "/b"},
				{Name: "TRITON_CACHE_DIR", Value: "/c"},
				{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/d"},
				{Name: "FLASHINFER_WORKSPACE_BASE", Value: "/e"},
				{Name: "TILELANG_CACHE_DIR", Value: "/g"},
				{Name: "CUTE_DSL_CACHE_DIR", Value: "/h"},
				{Name: "CUDA_TILE_CACHE_DIR", Value: "/i"},
				{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: "/p"},
				{Name: "HUMMING_CACHE_DIR", Value: "/q"},
				{Name: "TRTLLM_DG_CACHE_DIR", Value: "/o"},
				{Name: "B12X_COMPILE_CACHE_DIR", Value: "/j"},
				{Name: "QUACK_CACHE_DIR", Value: "/k"},
				{Name: "MINFER_FMHA_CACHE_DIR", Value: "/l"},
				{Name: "MM_SPARSE_ATTN_AOT_CACHE", Value: "/m"},
				{Name: "SGLANG_JIT_CACHE_DIR", Value: "/n"},
				{Name: "SGLANG_CACHE_DIR", Value: "/f"},
			},
		},
		{
			name:          "keeps FlashAttention's cache off when the runtime turns it off",
			env:           []corev1.EnvVar{{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED", Value: "0"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED", Value: "0"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED")...),
		},
		{
			// The runtime may not be able to write there, and FlashAttention fails when it cannot.
			name:          "does not turn on a cache that the runtime places itself",
			env:           []corev1.EnvVar{{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: "/elsewhere/fa"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: "/elsewhere/fa"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(without(defaults(defaultVLLMCachePath), "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR"), "FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED")...),
		},
		{
			// Names are case sensitive: cuda_cache_path is not the driver's variable.
			name:          "matches names exactly",
			env:           []corev1.EnvVar{{Name: "cuda_cache_path", Value: "/b"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "cuda_cache_path", Value: "/b"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				defaults(defaultVLLMCachePath)...),
		},
		{
			// TRITON_CACHE_DIR would win over it.
			name:          "leaves Triton's cache where TRITON_HOME puts it",
			env:           []corev1.EnvVar{{Name: "TRITON_HOME", Value: "/elsewhere"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "TRITON_HOME", Value: "/elsewhere"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "TRITON_CACHE_DIR")...),
		},
		{
			name:          "leaves a Triton cache path alone",
			ociPath:       tritonOCIPath,
			containerPath: "/cache/triton",
		},
		{
			// Without its FA3 kernels, SGLang needs files that its image keeps in its own cache folder.
			name:          "leaves SGLang's cache alone when it turns its FA3 kernels off",
			env:           []corev1.EnvVar{{Name: "SGLANG_USE_SGL_FA3_KERNEL", Value: "0"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "SGLANG_USE_SGL_FA3_KERNEL", Value: "0"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "SGLANG_CACHE_DIR")...),
		},
		{
			// SGLang stops at a kernel that is not in its cache, so its image has them in the default folder.
			name:          "leaves SGLang's own kernels alone when it must not compile any",
			env:           []corev1.EnvVar{{Name: "SGLANG_CRASH_ON_JIT_COMPILE", Value: "1"}},
			ociPath:       defaultOCIPath,
			containerPath: defaultVLLMCachePath,
			want: append([]corev1.EnvVar{{Name: "SGLANG_CRASH_ON_JIT_COMPILE", Value: "1"}, {Name: vllmCacheRootEnv, Value: defaultVLLMCachePath}},
				without(defaults(defaultVLLMCachePath), "SGLANG_JIT_CACHE_DIR")...),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			container := &corev1.Container{Env: append([]corev1.EnvVar(nil), test.env...)}
			PinCacheEnvironment(container, BuiltInCacheFolders(), test.ociPath, test.containerPath)
			require.Equal(t, test.want, container.Env)
			// Pods with a cache for each of several GPU models get the variables once.
			PinCacheEnvironment(container, BuiltInCacheFolders(), test.ociPath, test.containerPath)
			require.Equal(t, test.want, container.Env)
		})
	}
}

// The webhook sets only the variables that move a cache into the cache path, never one that
// changes what a runtime loads.
func TestPinCacheEnvironmentLeavesTheseAlone(t *testing.T) {
	container := &corev1.Container{}
	PinCacheEnvironment(container, BuiltInCacheFolders(), defaultOCIPath, defaultVLLMCachePath)
	set := map[string]string{}
	for _, variable := range container.Env {
		set[variable.Name] = variable.Value
	}
	for _, name := range []string{
		// Replaces the cubins that the image installs with flashinfer-cubin.
		"FLASHINFER_CUBIN_DIR",
		// vLLM keeps DeepGEMM's kernels in VLLM_CACHE_ROOT, and SGLang in SGLANG_CACHE_DIR.
		"DG_JIT_CACHE_DIR",
		// Holds Humming's locks, which are no kernels.
		"HUMMING_TMP_DIR",
		// Moves Hugging Face's downloads into the cache.
		"XDG_CACHE_HOME", "HF_HOME", "HOME",
	} {
		require.NotContains(t, set, name)
	}
	names := make([]string, 0, len(runtimeCacheFolders)+1)
	names = append(names, vllmCacheRootEnv)
	for _, cache := range runtimeCacheFolders {
		names = append(names, cache.Env)
		for name := range cache.Set {
			names = append(names, name)
		}
	}
	require.ElementsMatch(t, names, slices.Collect(maps.Keys(set)))
}

// Each cache has a folder of its own in the cache path, apart from the folders that vLLM makes
// there, and the capture sees each, as it does not see a hidden one.
func TestRuntimeCacheFoldersAreApart(t *testing.T) {
	seen := map[string]bool{}
	for _, cache := range runtimeCacheFolders {
		require.NotEmpty(t, cache.Folder)
		require.NotContains(t, cache.Folder, "/", cache.Env)
		require.False(t, strings.HasPrefix(cache.Folder, "."), cache.Env)
		require.NotContains(t, vllmCacheFolders, cache.Folder, cache.Env)
		require.False(t, seen[cache.Folder], cache.Folder)
		seen[cache.Folder] = true
	}
}

// SGLang reads its switches as true for true, 1, yes, y and on, and as false for false, 0, no, n and
// off, in any case. The webhook moves SGLang's cache only while the FA3 kernels are surely on, and
// SGLang's own kernels only while SGLang may surely compile them.
func TestRuntimeCacheFoldersFollowSGLangSwitches(t *testing.T) {
	valueFrom := &corev1.EnvVarSource{ConfigMapKeyRef: &corev1.ConfigMapKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "runtime"}, Key: "switch"}}
	for _, decides := range []struct {
		name, cache                string
		whenUnset, whenOn, whenOff bool
	}{
		{name: "SGLANG_USE_SGL_FA3_KERNEL", cache: "SGLANG_CACHE_DIR", whenUnset: true, whenOn: true},
		{name: "SGLANG_CRASH_ON_JIT_COMPILE", cache: "SGLANG_JIT_CACHE_DIR", whenUnset: true, whenOff: true},
	} {
		value := func(value string) corev1.EnvVar { return corev1.EnvVar{Name: decides.name, Value: value} }
		for _, test := range []struct {
			name  string
			env   []corev1.EnvVar
			moves bool
		}{
			{name: "not set", moves: decides.whenUnset},
			{name: "true", env: []corev1.EnvVar{value("true")}, moves: decides.whenOn},
			{name: "1", env: []corev1.EnvVar{value("1")}, moves: decides.whenOn},
			{name: "YES", env: []corev1.EnvVar{value("YES")}, moves: decides.whenOn},
			{name: "y", env: []corev1.EnvVar{value("y")}, moves: decides.whenOn},
			{name: "On", env: []corev1.EnvVar{value("On")}, moves: decides.whenOn},
			{name: "False", env: []corev1.EnvVar{value("False")}, moves: decides.whenOff},
			{name: "0", env: []corev1.EnvVar{value("0")}, moves: decides.whenOff},
			{name: "no", env: []corev1.EnvVar{value("no")}, moves: decides.whenOff},
			{name: "n", env: []corev1.EnvVar{value("n")}, moves: decides.whenOff},
			{name: "OFF", env: []corev1.EnvVar{value("OFF")}, moves: decides.whenOff},
			// The webhook cannot read it.
			{name: "from a ConfigMap", env: []corev1.EnvVar{{Name: decides.name, ValueFrom: valueFrom}}},
			{name: "another value", env: []corev1.EnvVar{value("maybe")}},
			// Kubernetes uses the last of two variables of one name.
			{name: "the last value counts", env: []corev1.EnvVar{value("0"), value("1")}, moves: decides.whenOn},
		} {
			t.Run(decides.name+" "+test.name, func(t *testing.T) {
				folders := RuntimeCacheFolders(&corev1.Container{Env: test.env}, BuiltInCacheFolders())
				envs := make([]string, 0, len(folders))
				for _, cache := range folders {
					envs = append(envs, cache.Env)
				}
				require.Equal(t, test.moves, slices.Contains(envs, decides.cache), envs)
				require.Contains(t, envs, "CUDA_CACHE_PATH")
			})
		}
	}
}
