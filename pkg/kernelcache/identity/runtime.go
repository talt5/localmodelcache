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
	"encoding/json"
	"path"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/runtimeoptions"
)

// A cache fits a Pod only when the runtime computes the same keys for it, and runtimes hash much
// of their configuration into those keys: vLLM hashes over 200 of its environment variables.
// A cache that does not fit is still mounted, misses, and keeps the Pod from capturing one that
// does. So every argument and every variable that can change what a runtime compiles is part of
// the identity, except the arguments that are known to change only how it serves.

// serveOnlyFlags take the given number of values; -1 takes all that follow.
var serveOnlyFlags = map[string]int{
	"--allow-credentials":                0,
	"--allowed-headers":                  1,
	"--allowed-methods":                  1,
	"--allowed-origins":                  1,
	"--api-key":                          1,
	"--chat-template":                    1,
	"--chat-template-content-format":     1,
	"--disable-fastapi-docs":             0,
	"--disable-log-requests":             0,
	"--disable-log-stats":                0,
	"--disable-uvicorn-access-log":       0,
	"--download-dir":                     1,
	"--enable-auto-tool-choice":          0,
	"--enable-force-include-usage":       0,
	"--enable-log-requests":              0,
	"--enable-metrics":                   0,
	"--enable-prompt-tokens-details":     0,
	"--enable-request-id-headers":        0,
	"--enable-server-load-tracking":      0,
	"--gpu-memory-utilization":           1,
	"--host":                             1,
	"--hf-token":                         1,
	"--log-level":                        1,
	"--log-requests":                     0,
	"--max-log-len":                      1,
	"--mem-fraction-static":              1,
	"--middleware":                       1,
	"--port":                             1,
	"--reasoning-parser":                 1,
	"--response-role":                    1,
	"--root-path":                        1,
	"--served-model-name":                -1,
	"--ssl-ca-certs":                     1,
	"--ssl-cert-reqs":                    1,
	"--ssl-certfile":                     1,
	"--ssl-keyfile":                      1,
	"--swap-space":                       1,
	"--tool-call-parser":                 1,
	"--tool-parser-plugin":               1,
	"--uvicorn-log-level":                1,
	"--uds":                              1,
	"--api-server-count":                 1,
	"--disable-frontend-multiprocessing": 0,
}

// runtimeEnvPrefixes name the variables that can change what a runtime compiles, or where it
// looks for the caches.
var runtimeEnvPrefixes = []string{
	"VLLM_", "SGLANG_", "TORCH_", "TORCHINDUCTOR_", "TRITON_", "CUDA_", "FLASHINFER_", "TILELANG_", "CUTE_DSL_",
	"FLASH_ATTENTION_", "HUMMING_", "TRTLLM_", "B12X_", "QUACK_", "MINFER_", "MM_SPARSE_ATTN_",
	// FlashAttention's log level, which is part of the keys of its kernels.
	"FA_LOG_LEVEL",
}

// runtimeEnvNames name the user, since torch names some of its caches after the user and the keys
// of vLLM's compiled models differ between users.
var runtimeEnvNames = map[string]bool{"USER": true, "LOGNAME": true, "HOME": true}

// huggingFaceEnvNames name the variables of Hugging Face's offline mode and cache. In offline
// mode, vLLM replaces a model ID such as Qwen/Qwen3-4B with the path of its snapshot in the
// Hugging Face cache, and that path is part of the keys of its compiled models. They count only
// when the runtime may serve a model ID: vLLM keys a local model by its path either way.
var huggingFaceEnvNames = map[string]bool{
	"HF_HUB_OFFLINE": true, "TRANSFORMERS_OFFLINE": true,
	"HF_HOME": true, "HF_HUB_CACHE": true, "HUGGINGFACE_HUB_CACHE": true, "XDG_CACHE_HOME": true,
}

// modelFlags name the model that a runtime serves: vLLM's option, and SGLang's two.
var modelFlags = map[string]bool{"--model": true, "--model-path": true}

// localModelPrefixes start the models that vLLM loads without Hugging Face: paths, and the object
// stores that it reads directly.
var localModelPrefixes = []string{"/", "./", "../", "s3://", "gs://", "az://"}

// VLLM_CACHE_ROOT only moves the cache, and the webhook mounts the cache where it points.
const vllmCacheRootEnv = "VLLM_CACHE_ROOT"

// RuntimeArgsHash identifies the arguments of a runtime container that can change what it
// compiles: all of them but the ones that only change how it serves, and the factors, which
// are compared with their defaults left out. It is empty when no argument remains.
func RuntimeArgsHash(container *corev1.Container) string {
	tokens := withoutLauncher(runtimeoptions.Tokens(container))
	factorFlags := factorFlagArity()
	positional := []string{}
	options := []string{}
	for index := 0; index < len(tokens); {
		token := tokens[index]
		index++
		if !isFlag(token) {
			positional = append(positional, token)
			continue
		}
		name, value, inline := strings.Cut(token, "=")
		name = normalizeFlag(name)
		values := []string{}
		count, serveOnly := serveOnlyFlags[name]
		factorCount, factor := factorFlags[name]
		switch {
		case inline:
			values = append(values, value)
		case factor && factorCount == 0:
			// A boolean option can take an explicit value.
			if index < len(tokens) && isBooleanToken(tokens[index]) {
				index++
			}
		case factor || (serveOnly && count == 1):
			if index < len(tokens) && !isFlag(tokens[index]) {
				values = append(values, tokens[index])
				index++
			}
		case !serveOnly || count < 0:
			for index < len(tokens) && !isFlag(tokens[index]) {
				values = append(values, tokens[index])
				index++
			}
		}
		if serveOnly || factor {
			continue
		}
		options = append(options, name+"="+strings.Join(values, "\x00"))
	}
	if len(positional) == 0 && len(options) == 0 {
		return ""
	}
	sort.Strings(options)
	return HashStrings(append(append(positional, "\x00options"), options...))
}

// RuntimeEnvHash identifies the environment and user of a runtime container that can change
// what it compiles, and the caches that the webhook points into the cache path, of the ones that
// kernelcache.ResolveCacheFolders returns for the cluster. A variable that the container reads from
// elsewhere counts by its source, whose content the webhook cannot see. It is empty when there is
// none.
func RuntimeEnvHash(pod *corev1.Pod, container *corev1.Container, caches []kernelcache.CacheFolder) string {
	entries := []string{}
	for _, source := range container.EnvFrom {
		// Any variable can come from it.
		encoded, _ := json.Marshal(source)
		entries = append(entries, "envFrom="+string(encoded))
	}
	model, _, known := ServedModel(container)
	localModel := known && IsLocalModel(model)
	cacheEnv := map[string]bool{}
	for _, cache := range caches {
		cacheEnv[cache.Env] = true
		for name := range cache.Set {
			cacheEnv[name] = true
		}
	}
	for _, variable := range container.Env {
		counts := runtimeEnvVariable(variable.Name) || cacheEnv[variable.Name]
		if !counts || (localModel && huggingFaceEnvNames[variable.Name]) {
			continue
		}
		if variable.ValueFrom != nil {
			encoded, _ := json.Marshal(variable.ValueFrom)
			entries = append(entries, variable.Name+"<-"+string(encoded))
			continue
		}
		entries = append(entries, variable.Name+"="+variable.Value)
	}
	if user := runAsUser(pod, container); user != nil {
		entries = append(entries, "runAsUser="+strconv.FormatInt(*user, 10))
	}
	// The webhook points these caches into the cache path, so the cache holds them. A cache captured
	// before it moved one, or into another folder, lacks what the runtime looks for there.
	for _, cache := range kernelcache.RuntimeCacheFolders(container, caches) {
		entries = append(entries, "cacheFolder:"+cache.Env+"="+cache.Folder)
		for _, variable := range cache.SetVariables(container) {
			entries = append(entries, "cacheSet:"+variable.Name+"="+variable.Value)
		}
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Strings(entries)
	return HashStrings(entries)
}

// ServedModel returns the model that a runtime container serves, as its arguments name it, and
// the revision that they pin. known is false when they do not name the model, or name it through
// a variable, which only the kubelet or the shell expands.
func ServedModel(container *corev1.Container) (model, revision string, known bool) {
	all := runtimeoptions.Tokens(container)
	tokens := withoutLauncher(all)
	// `vllm serve` and `sglang serve` take the model as their first argument. The first argument
	// of another program, such as an image's entrypoint, is no model.
	if len(all) > 2 && (path.Base(all[0]) == "vllm" || path.Base(all[0]) == "sglang") && all[1] == "serve" && !isFlag(tokens[0]) {
		model = tokens[0]
	}
	for index := 0; index < len(tokens); index++ {
		name, value, inline := strings.Cut(tokens[index], "=")
		name = normalizeFlag(name)
		if !modelFlags[name] && name != "--revision" {
			continue
		}
		if !inline {
			if index+1 >= len(tokens) || isFlag(tokens[index+1]) {
				continue
			}
			index++
			value = tokens[index]
		}
		if name == "--revision" {
			revision = value
		} else {
			model = value
		}
	}
	if model == "" || strings.Contains(model, "$") {
		return "", revision, false
	}
	return model, revision, true
}

// IsLocalModel reports whether vLLM loads a model without Hugging Face, so that neither its
// offline mode nor its cache changes the keys of the compiled model. A relative path that does
// not start with ./ may be a model ID: only the container knows whether it exists.
func IsLocalModel(model string) bool {
	for _, prefix := range localModelPrefixes {
		if strings.HasPrefix(model, prefix) {
			return true
		}
	}
	return false
}

// NormalizeRuntimeImage writes an image reference the way the registry resolves it, so that the
// spellings of one image select the same caches: docker.io for an image without a registry,
// library/ for an official image, and no tag next to a digest.
func NormalizeRuntimeImage(image string) string {
	image = strings.TrimSpace(image)
	name, digest, hasDigest := strings.Cut(image, "@")
	tag := ""
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name, tag = name[:colon], name[colon+1:]
	}
	if name == "" {
		return image
	}
	registry, repository, found := strings.Cut(name, "/")
	if !found || (!strings.ContainsAny(registry, ".:") && registry != "localhost") {
		registry, repository = "docker.io", name
	}
	registry = strings.ToLower(registry)
	if registry == "index.docker.io" || registry == "registry-1.docker.io" {
		registry = "docker.io"
	}
	if registry == "docker.io" && !strings.Contains(repository, "/") {
		repository = "library/" + repository
	}
	normalized := registry + "/" + repository
	switch {
	case hasDigest:
		return normalized + "@" + digest
	case tag != "":
		return normalized + ":" + tag
	default:
		return normalized
	}
}

// withoutLauncher drops the program that starts the server, so that `vllm serve MODEL`, a
// Python module and an image entrypoint that runs either select the same caches.
func withoutLauncher(tokens []string) []string {
	if len(tokens) == 0 {
		return tokens
	}
	switch program := path.Base(tokens[0]); {
	case program == "vllm" || program == "sglang":
		tokens = tokens[1:]
		if len(tokens) > 0 && tokens[0] == "serve" {
			tokens = tokens[1:]
		}
	case strings.HasPrefix(program, "python"):
		tokens = tokens[1:]
		if len(tokens) > 1 && tokens[0] == "-m" {
			tokens = tokens[2:]
		}
	}
	return tokens
}

// factorFlagArity returns the flags that factors cover: 0 for a boolean, else 1.
func factorFlagArity() map[string]int {
	flags := map[string]int{}
	for _, definition := range runtimeConfigFactorDefinitions {
		count := 1
		if definition.ValueType == factorValueBoolean {
			count = 0
		}
		for _, alias := range definition.OptionAliases {
			flags[normalizeFlag(alias)] = count
			if count == 0 && strings.HasPrefix(alias, "--") {
				flags[normalizeFlag("--no-"+strings.TrimPrefix(alias, "--"))] = 0
			}
		}
	}
	return flags
}

// normalizeFlag writes a long flag with dashes, as runtimes accept both.
func normalizeFlag(flag string) string {
	if strings.HasPrefix(flag, "--") {
		return "--" + strings.ReplaceAll(strings.TrimPrefix(flag, "--"), "_", "-")
	}
	return flag
}

func isFlag(token string) bool {
	if len(token) < 2 || token[0] != '-' {
		return false
	}
	// A negative number is a value.
	_, err := strconv.ParseFloat(token, 64)
	return err != nil
}

func isBooleanToken(token string) bool {
	switch strings.ToLower(token) {
	case "true", "false", "1", "0":
		return true
	default:
		return false
	}
}

func runtimeEnvVariable(name string) bool {
	if name == vllmCacheRootEnv {
		return false
	}
	if runtimeEnvNames[name] || huggingFaceEnvNames[name] {
		return true
	}
	for _, prefix := range runtimeEnvPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// runAsUser returns the user that the Pod sets for the container, nil when its image decides.
// OpenShift gives one only after admission, so a Pod there has none here.
func runAsUser(pod *corev1.Pod, container *corev1.Container) *int64 {
	if container.SecurityContext != nil && container.SecurityContext.RunAsUser != nil {
		return container.SecurityContext.RunAsUser
	}
	if pod != nil && pod.Spec.SecurityContext != nil {
		return pod.Spec.SecurityContext.RunAsUser
	}
	return nil
}
