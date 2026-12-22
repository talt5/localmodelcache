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
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
)

const (
	vllmCacheRootEnv = "VLLM_CACHE_ROOT"
	// defaultVLLMCachePath is where the webhook mounts the cache, and points vLLM to, when the
	// runtime sets no VLLM_CACHE_ROOT, and no HOME that the cache can follow. It is not vLLM's own
	// default under the HOME of the image: images often make /root 0700, which keeps out the
	// non-root UID that OpenShift runs them as.
	defaultVLLMCachePath = "/var/cache/vllm"
	defaultOCIPath       = "io.vllm.cache"
	tritonOCIPath        = "io.triton.cache"
)

// MCVContainerName is the capture sidecar that the kernel cache webhook added to Pods before
// 0.7. It is never the runtime container.
const MCVContainerName = "mcv"

// ResolveRuntimeContainerName resolves the container that owns a cache path. The requested
// name wins; otherwise the Pod's only container other than a capture sidecar is used. Pods
// with several containers name theirs with the local.cache.ai/kernelcache-container
// annotation.
func ResolveRuntimeContainerName(containers []corev1.Container, requested string) (string, error) {
	if requested != "" {
		if hasContainer(containers, requested) {
			return requested, nil
		}
		return "", fmt.Errorf("cache container %q was not found", requested)
	}

	runtime := ""
	for _, container := range containers {
		if container.Name == MCVContainerName {
			continue
		}
		if runtime != "" {
			return "", fmt.Errorf("the Pod has several containers; set the %s annotation to the runtime container", constants.KernelCacheContainerAnnotationKey)
		}
		runtime = container.Name
	}
	if runtime == "" {
		return "", errors.New("the Pod has no runtime container")
	}
	return runtime, nil
}

// ResolveContainerPath resolves the cache path for a runtime container.
// An explicit path takes precedence over VLLM_CACHE_ROOT and the default path.
func ResolveContainerPath(container *corev1.Container, requested string) (string, error) {
	if requested != "" {
		return requested, nil
	}
	if container == nil {
		return "", errors.New("container is required when containerPath is not specified")
	}

	// Kubernetes uses the last of two variables of one name.
	for _, env := range slices.Backward(container.Env) {
		if env.Name != vllmCacheRootEnv {
			continue
		}
		if env.ValueFrom != nil {
			return "", fmt.Errorf("%s uses valueFrom; provide containerPath explicitly", env.Name)
		}
		if env.Value == "" {
			return "", fmt.Errorf("%s is empty; provide containerPath explicitly", env.Name)
		}
		return env.Value, nil
	}

	return defaultVLLMCachePath, nil
}

// SetsCacheRoot reports whether a container has VLLM_CACHE_ROOT, which decides its cache path.
func SetsCacheRoot(container *corev1.Container) bool {
	return hasEnv(container, vllmCacheRootEnv)
}

// DefaultPathUse returns what of a container names a folder of the default cache path, which the
// webhook makes: a variable, a volume, or its command. It is empty when nothing does.
func DefaultPathUse(container *corev1.Container) string {
	for _, env := range container.Env {
		if strings.Contains(env.Value, defaultVLLMCachePath) {
			return "variable " + env.Name
		}
	}
	for _, mount := range container.VolumeMounts {
		if strings.HasPrefix(path.Clean(mount.MountPath)+"/", defaultVLLMCachePath+"/") {
			return "volume " + mount.Name
		}
	}
	if slices.ContainsFunc(slices.Concat(container.Command, container.Args), func(argument string) bool { return strings.Contains(argument, defaultVLLMCachePath) }) {
		return "command"
	}
	return ""
}

// IsVLLMCache reports whether an OCI cache path, or the default one if it is empty, holds the
// cache of vLLM, whose folder the webhook sets.
func IsVLLMCache(ociPath string) bool {
	return ociPath == "" || ociPath == defaultOCIPath
}

// ResolveConsumerContainerPath resolves where a Pod that uses a cache needs it. vLLM reads its
// cache from VLLM_CACHE_ROOT, so a runtime that sets its own gets the vLLM cache there, whatever
// path the Pod that captured it used. Otherwise the recorded path applies.
func ResolveConsumerContainerPath(container *corev1.Container, ociPath, recorded string) (string, error) {
	if ociPath == defaultOCIPath && container != nil {
		for _, env := range container.Env {
			if env.Name == vllmCacheRootEnv {
				return ResolveContainerPath(container, "")
			}
		}
	}
	return ResolveContainerPath(container, recorded)
}

// runtimeCacheFolders are the caches that runtimes and their kernel libraries write outside
// VLLM_CACHE_ROOT, with the folder of the cache path that each gets. They are the built-in caches,
// to which kernelcache.runtimeCaches adds. The release check (hack/release-check/runtime-caches.py)
// reads them, and finds the ones that a new release of vLLM or SGLang brought in. vLLM 0.35 already
// keeps DeepGEMM's kernels in VLLM_CACHE_ROOT, but FlashInfer's autotuning goes to FlashInfer's own
// workspace. Some caches are left alone on purpose, and refusedCacheEnvs keeps users from adding them:
//   - FLASHINFER_CUBIN_DIR replaces the cubins that the image installs (flashinfer-cubin), so a
//     runtime would download them again, which fails in an air-gapped cluster.
//   - XDG_CACHE_HOME would bring the models that Hugging Face downloads into the cache.
//   - HOME would move every cache at once, and hide the models and tokens of Hugging Face from the
//     runtime.
var runtimeCacheFolders = []CacheFolder{
	// The CUDA driver's JIT cache, ~/.nv/ComputeCache by default.
	{Env: "CUDA_CACHE_PATH", Folder: "nv"},
	// Triton's kernels and launchers, ~/.triton/cache by default. While it is unset, torch moves them
	// into the folder of a model that it compiles, but not when vLLM loads that model later, which
	// then compiles Triton's other kernels, such as its sampler's, at every start.
	{Env: tritonCacheDirEnv, Folder: "triton"},
	// Inductor's cache, in /tmp by default. vLLM on GPUs sets its own for the models it compiles.
	{Env: "TORCHINDUCTOR_CACHE_DIR", Folder: "inductor"},
	// FlashInfer's JIT modules, autotuning and downloaded cubins, under ~/.cache/flashinfer by
	// default.
	{Env: "FLASHINFER_WORKSPACE_BASE", Folder: "flashinfer"},
	// TileLang's kernels, ~/.tilelang/cache by default. vLLM compiles the mHC kernels of DeepSeek V4
	// and later with it.
	{Env: "TILELANG_CACHE_DIR", Folder: "tilelang"},
	// The kernels of functions decorated with CuTeDSL's cute.jit, under /tmp by default. What
	// cute.compile compiles, as most of vLLM's CuTeDSL kernels, is never written to disk, unless the
	// library does so itself, as FlashAttention 4 does.
	{Env: "CUTE_DSL_CACHE_DIR", Folder: "cutedsl"},
	// cuTile's kernels, which some of FlashInfer's are, ~/.cache/cutile-python by default.
	{Env: "CUDA_TILE_CACHE_DIR", Folder: "cutile"},
	// FlashAttention 4's kernels, which vLLM uses on data-center Blackwell GPUs and for some models on
	// Hopper GPUs, under /tmp by default.
	{Env: "FLASH_ATTENTION_CUTE_DSL_CACHE_DIR", Folder: "flashattention", Set: map[string]string{"FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED": "1"}},
	// Humming's kernels, ~/.humming/cache by default. vLLM prefers them for quantized models on
	// Hopper GPUs. Its locks stay in HUMMING_TMP_DIR.
	{Env: "HUMMING_CACHE_DIR", Folder: "humming"},
	// The DeepGEMM kernels that FlashInfer compiles with nvcc for FP8 models on Hopper GPUs,
	// ~/.tensorrt_llm by default. vLLM's and SGLang's own DeepGEMM have caches of their own.
	{Env: "TRTLLM_DG_CACHE_DIR", Folder: "trtllm_dg"},
	// The kernels of b12x, a part of FlashInfer that vLLM 0.35 uses for attention and quantized models on
	// RTX PRO GPUs, ~/.cache/b12x/compile by default.
	{Env: "B12X_COMPILE_CACHE_DIR", Folder: "b12x"},
	// The kernels of QuACK's own functions, under /tmp by default. SGLang can multiply with them on RTX
	// PRO GPUs.
	{Env: "QUACK_CACHE_DIR", Folder: "quack"},
	// The kernels of MiniMax M3's sparse attention in vLLM, ~/.cache/minfer by default: those that nvcc
	// compiles, and those of CuTeDSL.
	{Env: "MINFER_FMHA_CACHE_DIR", Folder: "minfer_fmha"},
	{Env: "MM_SPARSE_ATTN_AOT_CACHE", Folder: "minfer_mm_sparse_attn"},
	// SGLang's own kernels, ~/.cache/sglang/jit by default, wherever SGLANG_CACHE_DIR is.
	{Env: sglangJITCacheDirEnv, Folder: "sglang_jit"},
	// SGLang 1.0 keeps DeepGEMM, CuTe, Triton, Inductor, FlashInfer and the CUDA driver's caches
	// there, unless they are set.
	{Env: sglangCacheDirEnv, Folder: "sglang"},
}

// BuiltInCacheFolders returns the caches that the webhook points into the cache path of every runtime,
// before kernelcache.runtimeCaches changes them.
func BuiltInCacheFolders() []CacheFolder {
	return slices.Clone(runtimeCacheFolders)
}

const (
	tritonCacheDirEnv = "TRITON_CACHE_DIR"
	// tritonHomeEnv places Triton's cache as well, and TRITON_CACHE_DIR would win over it.
	tritonHomeEnv        = "TRITON_HOME"
	sglangCacheDirEnv    = "SGLANG_CACHE_DIR"
	sglangJITCacheDirEnv = "SGLANG_JIT_CACHE_DIR"
)

// sglangSwitch is a switch of SGLang that decides whether the webhook moves one of its caches.
type sglangSwitch struct {
	name string
	// unset is the value that SGLang takes when the switch is not set.
	unset bool
	// moves is the value with which the webhook moves the cache. With the other one, SGLang needs files
	// that its image keeps in the cache's own folder, which the cache's variable would hide.
	moves bool
}

var sglangSwitches = map[string]sglangSwitch{
	sglangCacheDirEnv: {name: "SGLANG_USE_SGL_FA3_KERNEL", unset: true, moves: true},
	// SGLang stops when a kernel is not in its cache, so the image has them all.
	sglangJITCacheDirEnv: {name: "SGLANG_CRASH_ON_JIT_COMPILE", unset: false, moves: false},
}

// CacheSwitch returns the switch of the runtime that decides whether the webhook sets a cache's
// variable, if there is one.
func CacheSwitch(cacheEnv string) string {
	return sglangSwitches[cacheEnv].name
}

// RuntimeCacheFolders returns the caches, of the ones that the webhook knows, that it points into the
// cache path of a container, in the order in which it adds their variables: those whose variable the
// container does not set itself. They are part of a cache's identity, so it depends only on the
// container and on the caches that ResolveCacheFolders returns for the cluster.
func RuntimeCacheFolders(container *corev1.Container, caches []CacheFolder) []CacheFolder {
	set := make(map[string]bool, len(container.Env))
	for _, env := range container.Env {
		set[env.Name] = true
	}
	folders := make([]CacheFolder, 0, len(caches))
	for _, cache := range caches {
		if set[cache.Env] ||
			(cache.Env == tritonCacheDirEnv && set[tritonHomeEnv]) ||
			!movesCache(container, cache.Env) {
			continue
		}
		folders = append(folders, cache)
	}
	return folders
}

// movesCache reports whether the container's switches surely let the webhook move a cache. SGLang reads
// true, 1, yes, y and on in any case as true, and false, 0, no, n and off as false.
func movesCache(container *corev1.Container, cacheEnv string) bool {
	decides, ok := sglangSwitches[cacheEnv]
	if !ok {
		return true
	}
	// Kubernetes uses the last of two variables of one name.
	for _, env := range slices.Backward(container.Env) {
		if env.Name != decides.name {
			continue
		}
		value := strings.ToLower(strings.TrimSpace(env.Value))
		switch {
		case slices.Contains([]string{"true", "1", "yes", "y", "on"}, value):
			return decides.moves
		case slices.Contains([]string{"false", "0", "no", "n", "off"}, value):
			return !decides.moves
		}
		// The webhook cannot read a value from elsewhere, and SGLang refuses any other.
		return false
	}
	return decides.unset == decides.moves
}

// PinCacheEnvironment points the runtime's caches into the vLLM cache path that the kernel cache
// mounts, so that the capture takes them and later Pods load them. Without VLLM_CACHE_ROOT, vLLM
// derives its cache from HOME, which the image or the platform sets (OpenShift runs images with
// HOME=/), and would write beside the mount; the other caches live under HOME or /tmp. A variable
// that the container sets itself, to any value, is kept, and a cache that it places itself is not
// turned on either. One that it sets only through envFrom is not seen, and the value set here wins,
// as env does over envFrom.
func PinCacheEnvironment(container *corev1.Container, caches []CacheFolder, ociPath, containerPath string) {
	if ociPath != defaultOCIPath {
		return
	}
	folders := RuntimeCacheFolders(container, caches)
	if !hasEnv(container, vllmCacheRootEnv) {
		container.Env = append(container.Env, corev1.EnvVar{Name: vllmCacheRootEnv, Value: containerPath})
	}
	for _, cache := range folders {
		container.Env = append(container.Env, corev1.EnvVar{Name: cache.Env, Value: path.Join(containerPath, cache.Folder)})
		container.Env = append(container.Env, cache.SetVariables(container)...)
	}
}

// hasEnv reports whether the container sets a variable, to any value.
func hasEnv(container *corev1.Container, name string) bool {
	for _, env := range container.Env {
		if env.Name == name {
			return true
		}
	}
	return false
}

// ResolveOCIPath resolves and validates an OCI cache path supported by the MCV
// image format. An empty value selects the default path.
func ResolveOCIPath(requested string) (string, error) {
	if requested == "" {
		return defaultOCIPath, nil
	}
	if requested != defaultOCIPath && requested != tritonOCIPath {
		return "", fmt.Errorf("unsupported OCI path %q; supported paths are %q and %q", requested, defaultOCIPath, tritonOCIPath)
	}
	return requested, nil
}

func hasContainer(containers []corev1.Container, name string) bool {
	for _, container := range containers {
		if container.Name == name {
			return true
		}
	}
	return false
}
