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

package identity

import (
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/talt5/localmodelcache/pkg/kernelcache"
)

func TestRuntimeArgsHash(t *testing.T) {
	hash := func(command []string, args ...string) string {
		return RuntimeArgsHash(&corev1.Container{Command: command, Args: args})
	}
	vllm := []string{"vllm", "serve"}
	base := hash(vllm, "Qwen/Qwen3-0.6B", "--enable-lora", "--max-loras", "4")
	require.NotEmpty(t, base)

	same := map[string]string{
		"serving options": hash(vllm, "Qwen/Qwen3-0.6B", "--port", "8000", "--enable-lora", "--api-key", "secret",
			"--served-model-name", "a", "b", "--max-loras", "4", "--gpu-memory-utilization=0.8", "--host", "0.0.0.0"),
		"order and underscores": hash(vllm, "Qwen/Qwen3-0.6B", "--max_loras=4", "--enable_lora"),
		"options that factors cover": hash(vllm, "Qwen/Qwen3-0.6B", "--enable-lora", "--max-loras", "4",
			"--tensor-parallel-size", "2", "--enforce-eager", "--max-model-len", "4096"),
		"launcher": hash([]string{"/usr/local/bin/vllm", "serve"}, "Qwen/Qwen3-0.6B", "--enable-lora", "--max-loras", "4"),
	}
	for name, other := range same {
		require.Equal(t, base, other, name)
	}
	different := map[string]string{
		"an option that changes kernels": hash(vllm, "Qwen/Qwen3-0.6B", "--max-loras", "4"),
		"its value":                      hash(vllm, "Qwen/Qwen3-0.6B", "--enable-lora", "--max-loras", "8"),
		"the model":                      hash(vllm, "Qwen/Qwen3-1.7B", "--enable-lora", "--max-loras", "4"),
	}
	for name, other := range different {
		require.NotEqual(t, base, other, name)
	}
	require.Empty(t, hash(vllm, "--port", "8000", "--tensor-parallel-size", "2"), "no option that only factors or serving use")
}

func TestRuntimeEnvHash(t *testing.T) {
	hash := func(user *int64, env ...corev1.EnvVar) string {
		pod := &corev1.Pod{Spec: corev1.PodSpec{SecurityContext: &corev1.PodSecurityContext{RunAsUser: user}}}
		return RuntimeEnvHash(pod, &corev1.Container{Env: env}, kernelcache.BuiltInCacheFolders())
	}
	require.Equal(t, hash(nil), hash(nil, corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: "/cache"}, corev1.EnvVar{Name: "HF_TOKEN", Value: "token"}),
		"the cache root and other programs' variables leave caches alone")

	base := hash(nil, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"})
	require.NotEmpty(t, base)
	require.Equal(t, base, hash(nil, corev1.EnvVar{Name: "HF_TOKEN", Value: "token"}, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"}))
	require.NotEqual(t, base, hash(nil, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASH_ATTN"}))
	require.NotEqual(t, base, hash(ptr.To[int64](1000), corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"}),
		"vLLM keys its compiled models by user")
	require.NotEqual(t, base, hash(nil, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"},
		corev1.EnvVar{Name: "VLLM_API_KEY", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "key"}}}))
	for _, name := range []string{"HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE", "HF_HOME", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "XDG_CACHE_HOME"} {
		require.NotEqual(t, base, hash(nil, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"}, corev1.EnvVar{Name: name, Value: "1"}),
			"%s decides the path that vLLM keys its compiled models by, in offline mode", name)
	}
	for _, name := range []string{"FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED", "FLASH_ATTENTION_ARCH", "FA_LOG_LEVEL", "HUMMING_COMPILER"} {
		require.NotEqual(t, base, hash(nil, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"}, corev1.EnvVar{Name: name, Value: "1"}),
			"%s changes the kernels that a library compiles", name)
	}
}

func TestRuntimeEnvHashCountsHuggingFaceOnlyForModelIDs(t *testing.T) {
	backend := corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"}
	offline := corev1.EnvVar{Name: "HF_HUB_OFFLINE", Value: "1"}
	hfHome := corev1.EnvVar{Name: "HF_HOME", Value: "/data/hf"}
	hash := func(command []string, env ...corev1.EnvVar) string {
		return RuntimeEnvHash(nil, &corev1.Container{Command: command, Env: env}, kernelcache.BuiltInCacheFolders())
	}
	for name, command := range map[string][]string{
		"an absolute path":      {"vllm", "serve", "/models/qwen3-4b", "--port", "8000"},
		"a relative path":       {"vllm", "serve", "./qwen3-4b"},
		"SGLang's --model-path": {"python3", "-m", "sglang.launch_server", "--model-path", "../models/qwen3-4b"},
		"object storage":        {"vllm", "serve", "s3://models/qwen3-4b"},
	} {
		require.Equal(t, hash(command, backend), hash(command, backend, offline, hfHome),
			"%s: vLLM keys a local model by its path, offline or not", name)
	}
	for name, command := range map[string][]string{
		"a model ID":            {"vllm", "serve", "Qwen/Qwen3-4B"},
		"a model ID in --model": {"python3", "-m", "vllm.entrypoints.openai.api_server", "--model=Qwen/Qwen3-4B"},
		"a model in a variable": {"vllm", "serve", "$(MODEL)"},
		"no model":              {"/entrypoint.sh"},
	} {
		require.NotEqual(t, hash(command, backend), hash(command, backend, offline), "%s: offline mode", name)
		require.NotEqual(t, hash(command, backend), hash(command, backend, hfHome), "%s: the Hugging Face cache", name)
	}
}

func TestServedModel(t *testing.T) {
	for _, test := range []struct {
		name            string
		command         []string
		model, revision string
		known           bool
	}{
		{"vllm serve", []string{"vllm", "serve", "Qwen/Qwen3-4B", "--port", "8000"}, "Qwen/Qwen3-4B", "", true},
		{"a launcher path and a revision", []string{"/usr/local/bin/vllm", "serve", "/models/qwen3-4b", "--revision=abc"}, "/models/qwen3-4b", "abc", true},
		{"--model of a module", []string{"python3", "-m", "vllm.entrypoints.openai.api_server", "--model", "Qwen/Qwen3-4B", "--revision", "main"}, "Qwen/Qwen3-4B", "main", true},
		{"SGLang's --model-path", []string{"python3", "-m", "sglang.launch_server", "--model_path", "/models/qwen3-4b"}, "/models/qwen3-4b", "", true},
		{"a shell script", []string{"sh", "-c", "ray start --head; exec vllm serve Qwen/Qwen3-4B"}, "Qwen/Qwen3-4B", "", true},
		{"an image's entrypoint", []string{"/entrypoint.sh", "--port", "8000"}, "", "", false},
		{"a variable", []string{"vllm", "serve", "$(MODEL)"}, "", "", false},
		{"an option without its value", []string{"vllm", "serve", "--model", "--port", "8000"}, "", "", false},
	} {
		model, revision, known := ServedModel(&corev1.Container{Command: test.command})
		require.Equal(t, test.model, model, test.name)
		require.Equal(t, test.revision, revision, test.name)
		require.Equal(t, test.known, known, test.name)
	}
}

func TestNormalizeRuntimeImage(t *testing.T) {
	digest := "sha256:" + "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	for input, want := range map[string]string{
		"vllm/vllm-openai:v0.23.0":                 "docker.io/vllm/vllm-openai:v0.23.0",
		"docker.io/vllm/vllm-openai:v0.23.0":       "docker.io/vllm/vllm-openai:v0.23.0",
		"index.docker.io/vllm/vllm-openai:v0.23.0": "docker.io/vllm/vllm-openai:v0.23.0",
		"ubuntu:24.04":                             "docker.io/library/ubuntu:24.04",
		"Quay.IO/org/image:1":                      "quay.io/org/image:1",
		"localhost:5000/image:1":                   "localhost:5000/image:1",
		"registry.example:5000/a/b:v1@" + digest:   "registry.example:5000/a/b@" + digest,
	} {
		require.Equal(t, want, NormalizeRuntimeImage(input), input)
	}
}

func TestIsVersionedRuntimeImage(t *testing.T) {
	digest := "@sha256:" + "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	for image, want := range map[string]bool{
		"vllm/vllm-openai:v0.23.0":      true,
		"vllm/vllm-openai" + digest:     true,
		"vllm/vllm-openai:latest":       false,
		"vllm/vllm-openai":              false,
		"registry.example:5000/vllm":    false,
		"registry.example:5000/vllm:v1": true,
	} {
		require.Equal(t, want, IsVersionedRuntimeImage(image), image)
	}
}

func TestModelURIHashIgnoresSpelling(t *testing.T) {
	require.Equal(t, ModelURIHash("hf://Qwen/Qwen3-0.6B"), ModelURIHash("HF://qwen/Qwen3-0.6B/"))
	require.NotEqual(t, ModelURIHash("hf://Qwen/Qwen3-0.6B"), ModelURIHash("hf://Qwen/Qwen3-1.7B"))
}

func TestFactorsSetToTheirDefaultsMatchUnsetOnes(t *testing.T) {
	explicit := ExtractRuntimeConfigFactors(&corev1.Container{Args: []string{
		"--tensor-parallel-size", "1", "--pipeline-parallel-size", "1", "--dtype", "auto",
		"--kv-cache-dtype", "auto", "--enforce-eager=false",
	}})
	require.Equal(t, ExtractRuntimeConfigFactors(&corev1.Container{}), explicit)
	require.Equal(t, "2", ExtractRuntimeConfigFactors(&corev1.Container{Args: []string{"--tensor-parallel-size", "2"}})[TensorParallelSizeFactor])
}

// A library's other settings can change what it compiles, so the variables of each library whose cache
// is built in count.
func TestRuntimeEnvHashCountsTheSettingsOfTheBuiltInCaches(t *testing.T) {
	hash := func(env ...corev1.EnvVar) string {
		return RuntimeEnvHash(&corev1.Pod{}, &corev1.Container{Env: env}, kernelcache.BuiltInCacheFolders())
	}
	longNames := map[string]string{"CUTE": "CUTE_DSL", "FLASH": "FLASH_ATTENTION", "MM": "MM_SPARSE_ATTN"}
	for _, cache := range kernelcache.BuiltInCacheFolders() {
		library, _, found := strings.Cut(cache.Env, "_")
		require.True(t, found, cache.Env)
		if name, ok := longNames[library]; ok {
			library = name
		}
		setting := corev1.EnvVar{Name: library + "_OPT_LEVEL", Value: "2"}
		require.NotEqual(t, hash(), hash(setting), setting.Name)
	}
}

// The caches that the webhook points into the cache path are part of what a cache holds, so they
// count by their variable and folder. A cache captured before the webhook moved them does not fit.
func TestRuntimeEnvHashCountsTheCachesThatTheWebhookMoves(t *testing.T) {
	hash := func(env ...corev1.EnvVar) string {
		return RuntimeEnvHash(&corev1.Pod{}, &corev1.Container{Env: env}, kernelcache.BuiltInCacheFolders())
	}
	moved := hash()
	require.NotEmpty(t, moved, "the webhook moves every cache of a container that sets none")
	require.NotEqual(t, moved, hash(corev1.EnvVar{Name: "SGLANG_USE_SGL_FA3_KERNEL", Value: "0"}))

	// A container that places every cache itself counts only its own variables.
	own := []corev1.EnvVar{
		{Name: "CUDA_CACHE_PATH", Value: "/cache/nv"},
		{Name: "TRITON_CACHE_DIR", Value: "/cache/triton"},
		{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/cache/inductor"},
		{Name: "FLASHINFER_WORKSPACE_BASE", Value: "/cache/flashinfer"},
		{Name: "TILELANG_CACHE_DIR", Value: "/cache/tilelang"},
		{Name: "CUTE_DSL_CACHE_DIR", Value: "/cache/cutedsl"},
		{Name: "CUDA_TILE_CACHE_DIR", Value: "/cache/cutile"},
		{Name: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Value: "/cache/flashattention"},
		{Name: "HUMMING_CACHE_DIR", Value: "/cache/humming"},
		{Name: "TRTLLM_DG_CACHE_DIR", Value: "/cache/trtllm_dg"},
		{Name: "B12X_COMPILE_CACHE_DIR", Value: "/cache/b12x"},
		{Name: "QUACK_CACHE_DIR", Value: "/cache/quack"},
		{Name: "MINFER_FMHA_CACHE_DIR", Value: "/cache/minfer_fmha"},
		{Name: "MM_SPARSE_ATTN_AOT_CACHE", Value: "/cache/minfer_mm_sparse_attn"},
		{Name: "SGLANG_JIT_CACHE_DIR", Value: "/cache/sglang_jit"},
		{Name: "SGLANG_CACHE_DIR", Value: "/cache/sglang"},
	}
	entries := make([]string, 0, len(own))
	for _, variable := range own {
		entries = append(entries, variable.Name+"="+variable.Value)
	}
	sort.Strings(entries)
	require.Equal(t, HashStrings(entries), hash(own...))

	// One that places one cache itself has the others moved.
	require.NotEqual(t, moved, hash(own[0]))
	require.NotEqual(t, hash(own...), hash(own[0]))
}

// kernelcache.runtimeCaches adds caches to the built-in ones. A cache that was captured before lacks
// them, so an entry counts, and so do the variables that a container sets for it, whatever they are
// called.
func TestRuntimeEnvHashCountsTheAddedCaches(t *testing.T) {
	hash := func(configured map[string]*kernelcache.RuntimeCache, env ...corev1.EnvVar) string {
		caches, problems := kernelcache.ResolveCacheFolders(configured)
		require.Empty(t, problems)
		return RuntimeEnvHash(nil, &corev1.Container{Env: env}, caches)
	}
	entry := func(entry kernelcache.RuntimeCache) map[string]*kernelcache.RuntimeCache {
		return map[string]*kernelcache.RuntimeCache{"newlib": &entry}
	}
	added := entry(kernelcache.RuntimeCache{FolderEnv: "NEWLIB_CACHE_DIR"})
	switched := entry(kernelcache.RuntimeCache{FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "1"}})
	seen := map[string]string{}
	for name, value := range map[string]string{
		"built-in caches":        hash(nil),
		"added":                  hash(added),
		"added, in another path": hash(added, corev1.EnvVar{Name: "NEWLIB_CACHE_DIR", Value: "/elsewhere"}),
		"added, in a third path": hash(added, corev1.EnvVar{Name: "NEWLIB_CACHE_DIR", Value: "/somewhere"}),
		"switched on":            hash(switched),
		"switched on otherwise":  hash(entry(kernelcache.RuntimeCache{FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "2"}})),
		"switched off":           hash(switched, corev1.EnvVar{Name: "NEWLIB_CACHE", Value: "0"}),
		"a built-in one off":     hash(map[string]*kernelcache.RuntimeCache{"sglang": {Enabled: ptr.To(false)}}),
	} {
		require.Empty(t, seen[value], "%s and %s have the same hash", name, seen[value])
		seen[value] = name
	}
	require.Equal(t, hash(nil), hash(nil, corev1.EnvVar{Name: "NEWLIB_CACHE_DIR", Value: "/elsewhere"}), "a variable of no cache does not count")
}
