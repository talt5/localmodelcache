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
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

// RuntimeCache is an entry of kernelcache.runtimeCaches: a cache of a kernel library that the
// cluster's administrator adds to the built-in ones, by its folder of the cache path.
type RuntimeCache struct {
	// Enabled is false for a cache that the webhook leaves alone, such as a built-in one.
	Enabled *bool `json:"enabled,omitempty"`
	// FolderEnv is the variable that places the cache. The webhook sets it to the folder.
	FolderEnv string `json:"folderEnv,omitempty"`
	// Env are other variables that the webhook sets with it, such as one that turns the cache on.
	Env map[string]string `json:"env,omitempty"`
}

// off reports whether the entry only takes a cache away.
func (c *RuntimeCache) off() bool {
	return c.Enabled != nil && !*c.Enabled
}

// CacheFolder is a cache of the runtime that the webhook points into a folder of the cache path.
type CacheFolder struct {
	// Env is the variable that places the cache.
	Env string
	// Folder is the folder of the cache path that the cache goes to.
	Folder string
	// Set are the variables that the webhook sets with Env, unless the container has them.
	Set map[string]string
}

// names returns the variables that the webhook sets for the cache.
func (c CacheFolder) names() []string {
	return append([]string{c.Env}, slices.Sorted(maps.Keys(c.Set))...)
}

// SetVariables returns the variables that the webhook adds to a container for the cache, besides the
// one that places it: those that the container does not set itself.
func (c CacheFolder) SetVariables(container *corev1.Container) []corev1.EnvVar {
	var variables []corev1.EnvVar
	for _, name := range slices.Sorted(maps.Keys(c.Set)) {
		if !hasEnv(container, name) {
			variables = append(variables, corev1.EnvVar{Name: name, Value: c.Set[name]})
		}
	}
	return variables
}

// refusedCacheEnvs are the variables that no cache may set, with the reason.
var refusedCacheEnvs = map[string]string{
	vllmCacheRootEnv:        "it is the cache path itself, which the webhook sets",
	"FLASHINFER_CUBIN_DIR":  "it replaces the cubins that the image installs",
	"HOME":                  "it hides the models and tokens of Hugging Face from the runtime",
	"XDG_CACHE_HOME":        "it brings the models that Hugging Face downloads into the cache",
	"HF_HOME":               "it places the models that Hugging Face downloads",
	"HF_HUB_CACHE":          "it places the models that Hugging Face downloads",
	"HUGGINGFACE_HUB_CACHE": "it places the models that Hugging Face downloads",
	"TMPDIR":                "it places every temporary file of the runtime",
}

// vllmCacheFolders are the folders that vLLM makes in the cache path.
var vllmCacheFolders = []string{"torch_compile_cache", "deep_gemm", "flashinfer_autotune_cache", "modelinfos", "assets", "xla_cache", "startup_plan", "rocm_segmented_attention"}

// leftOutFolders are names of folders that a capture leaves out, wherever they are in the cache
// path, leftOutPrefixes start others, and unfinishedFolderPattern matches the names that libraries
// give to what they have not finished yet. snapshot.LeftOut in kernelcache/mcv has the same.
var (
	leftOutFolders          = []string{"huggingface", "paged_experts", "model_streamer", "ple"}
	leftOutPrefixes         = []string{"models--", "datasets--", "spaces--"}
	unfinishedFolderPattern = regexp.MustCompile(`\.tmp([.-]|$)`)
)

var (
	cacheFolderPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	envNamePattern     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// ResolveCacheFolders returns the caches that the webhook points into the cache path: the built-in
// ones, and those that kernelcache.runtimeCaches adds by their folder. An entry wins over the
// built-in caches that have its folder or one of its variables, so that a release that adds a cache
// which the cluster has already changes nothing there. An entry that cannot work is left out, and the
// problems name it: it must not cost the Pods their other caches. The chart refuses the same entries
// (values.schema.json, and localmodelcache.runtimeCaches in _helpers.tpl).
func ResolveCacheFolders(configured map[string]*RuntimeCache) (folders []CacheFolder, problems []string) {
	folders = slices.Clone(runtimeCacheFolders)
	var added []CacheFolder
	owners := map[string]string{}
	for _, folder := range slices.Sorted(maps.Keys(configured)) {
		entry := configured[folder]
		if entry == nil {
			// A null in the values takes the entry of another values file away.
			continue
		}
		cache := CacheFolder{Env: entry.FolderEnv, Folder: folder, Set: entry.Env}
		if err := validateRuntimeCache(entry, cache, owners); err != nil {
			problems = append(problems, fmt.Sprintf("kernelcache.runtimeCaches.%s has no effect: %v", folder, err))
			continue
		}
		if entry.off() {
			folders = slices.DeleteFunc(folders, func(other CacheFolder) bool {
				return other.Folder == folder || other.Env == entry.FolderEnv
			})
			continue
		}
		if cache.Env == "" {
			// A built-in cache that stays on.
			continue
		}
		for _, name := range cache.names() {
			owners[name] = folder
		}
		folders = slices.DeleteFunc(folders, func(other CacheFolder) bool {
			return other.Folder == folder || slices.ContainsFunc(other.names(), func(name string) bool { return slices.Contains(cache.names(), name) })
		})
		added = append(added, cache)
	}
	return append(folders, added...), problems
}

// validateRuntimeCache refuses an entry that cannot work. owners are the entries before it, by the
// variables that they set.
func validateRuntimeCache(entry *RuntimeCache, cache CacheFolder, owners map[string]string) error {
	if cache.Env == "" {
		// Only a built-in cache is known by its folder alone.
		if !slices.ContainsFunc(runtimeCacheFolders, func(builtIn CacheFolder) bool { return builtIn.Folder == cache.Folder }) {
			return errors.New("there is no built-in cache of this name, so folderEnv must name the variable that places the cache")
		}
		if entry.Enabled == nil || (!entry.off() && len(cache.Set) > 0) {
			return errors.New("folderEnv must name the variable that places the cache")
		}
		return nil
	}
	if entry.off() {
		return nil
	}
	if err := validateCacheFolder(cache); err != nil {
		return err
	}
	for _, name := range cache.names() {
		if owner, taken := owners[name]; taken {
			return fmt.Errorf("%s also sets %s", owner, name)
		}
	}
	return nil
}

// validateCacheFolder refuses a cache that would break the runtime, or that no capture would take.
func validateCacheFolder(cache CacheFolder) error {
	if !cacheFolderPattern.MatchString(cache.Folder) {
		return errors.New("the name must be one folder of the cache path: letters, digits, dots, dashes and underscores, and no dot first")
	}
	if slices.Contains(vllmCacheFolders, cache.Folder) {
		return errors.New("vLLM keeps something else in a folder of this name; choose another")
	}
	if slices.Contains(leftOutFolders, cache.Folder) || unfinishedFolderPattern.MatchString(cache.Folder) ||
		slices.ContainsFunc(leftOutPrefixes, func(prefix string) bool { return strings.HasPrefix(cache.Folder, prefix) }) {
		return errors.New("captures leave out a folder of this name, which holds models or unfinished files; choose another")
	}
	if _, twice := cache.Set[cache.Env]; twice {
		return fmt.Errorf("env must not set %s, which the webhook points to the folder", cache.Env)
	}
	for _, name := range cache.names() {
		if !envNamePattern.MatchString(name) {
			return fmt.Errorf("%q is not the name of a variable", name)
		}
		if reason, refused := refusedCacheEnvs[name]; refused {
			return fmt.Errorf("%s cannot be set: %s", name, reason)
		}
	}
	return nil
}
