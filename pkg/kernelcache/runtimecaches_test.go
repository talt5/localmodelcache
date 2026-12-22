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
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
)

func TestResolveCacheFolders(t *testing.T) {
	builtIn := func(but ...string) []CacheFolder {
		return slices.DeleteFunc(BuiltInCacheFolders(), func(cache CacheFolder) bool { return slices.Contains(but, cache.Folder) })
	}
	tests := []struct {
		name       string
		configured map[string]*RuntimeCache
		want       []CacheFolder
	}{
		{name: "nothing configured", want: builtIn()},
		{
			name:       "adds to the built-in caches, sorted by folder",
			configured: map[string]*RuntimeCache{"newlib": {FolderEnv: "NEWLIB_CACHE_DIR"}, "another": {FolderEnv: "ANOTHER_CACHE"}},
			want:       append(builtIn(), CacheFolder{Env: "ANOTHER_CACHE", Folder: "another"}, CacheFolder{Env: "NEWLIB_CACHE_DIR", Folder: "newlib"}),
		},
		{
			name:       "sets other variables with it",
			configured: map[string]*RuntimeCache{"newlib": {FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "1"}}},
			want:       append(builtIn(), CacheFolder{Env: "NEWLIB_CACHE_DIR", Folder: "newlib", Set: map[string]string{"NEWLIB_CACHE": "1"}}),
		},
		{
			name:       "turns a built-in cache off by its folder",
			configured: map[string]*RuntimeCache{"sglang": {Enabled: ptr.To(false)}},
			want:       builtIn("sglang"),
		},
		{
			name:       "turns a built-in cache off by its variable",
			configured: map[string]*RuntimeCache{"mine": {Enabled: ptr.To(false), FolderEnv: "TILELANG_CACHE_DIR"}},
			want:       builtIn("tilelang"),
		},
		{
			name:       "an entry that is off adds nothing",
			configured: map[string]*RuntimeCache{"newlib": {Enabled: ptr.To(false), FolderEnv: "NEWLIB_CACHE_DIR"}},
			want:       builtIn(),
		},
		{
			name:       "an entry that is off leaves its variable to another",
			configured: map[string]*RuntimeCache{"a": {Enabled: ptr.To(false), FolderEnv: "A"}, "b": {FolderEnv: "A"}},
			want:       append(builtIn(), CacheFolder{Env: "A", Folder: "b"}),
		},
		{
			name:       "an entry that is off is no problem next to one with its variable",
			configured: map[string]*RuntimeCache{"a": {FolderEnv: "A"}, "b": {Enabled: ptr.To(false), FolderEnv: "A"}},
			want:       append(builtIn(), CacheFolder{Env: "A", Folder: "a"}),
		},
		{
			name:       "keeps a built-in cache that is on",
			configured: map[string]*RuntimeCache{"sglang": {Enabled: ptr.To(true)}},
			want:       builtIn(),
		},
		{
			// A release adds a cache that the cluster has already, in another folder: the caches of the
			// cluster still fit.
			name:       "wins over a built-in cache with its variable",
			configured: map[string]*RuntimeCache{"mine": {FolderEnv: "TILELANG_CACHE_DIR"}},
			want:       append(builtIn("tilelang"), CacheFolder{Env: "TILELANG_CACHE_DIR", Folder: "mine"}),
		},
		{
			name:       "wins over a built-in cache whose variable it only sets",
			configured: map[string]*RuntimeCache{"mine": {FolderEnv: "MINE", Env: map[string]string{"TILELANG_CACHE_DIR": "/tmp/tilelang"}}},
			want:       append(builtIn("tilelang"), CacheFolder{Env: "MINE", Folder: "mine", Set: map[string]string{"TILELANG_CACHE_DIR": "/tmp/tilelang"}}),
		},
		{
			name:       "wins over a built-in cache with its folder",
			configured: map[string]*RuntimeCache{"tilelang": {FolderEnv: "TILELANG_HOME"}},
			want:       append(builtIn("tilelang"), CacheFolder{Env: "TILELANG_HOME", Folder: "tilelang"}),
		},
		{
			// The variables that a built-in cache sets with its own go with it.
			name:       "wins over a built-in cache that sets its variable",
			configured: map[string]*RuntimeCache{"mine": {FolderEnv: "MINE", Env: map[string]string{"FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED": "0"}}},
			want:       append(builtIn("flashattention"), CacheFolder{Env: "MINE", Folder: "mine", Set: map[string]string{"FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED": "0"}}),
		},
		{
			// Helm leaves a null for an entry that a later values file takes away.
			name:       "ignores null",
			configured: map[string]*RuntimeCache{"newlib": nil},
			want:       builtIn(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, problems := ResolveCacheFolders(test.configured)
			require.Empty(t, problems)
			require.Equal(t, test.want, got)
			require.Equal(t, runtimeCacheFolders, BuiltInCacheFolders(), "the built-in caches changed")
		})
	}
}

// A wrong entry costs the cluster that entry only: the result is the one without it.
func TestResolveCacheFoldersLeavesWrongEntriesOut(t *testing.T) {
	good := func() *RuntimeCache { return &RuntimeCache{FolderEnv: "NEWLIB_CACHE_DIR"} }
	for name, test := range map[string]struct {
		folder string
		entry  *RuntimeCache
		want   string
	}{
		"no variable":                      {"newlib", &RuntimeCache{}, "there is no built-in cache of this name, so folderEnv must name the variable"},
		"on, without a variable":           {"newlib", &RuntimeCache{Enabled: ptr.To(true)}, "there is no built-in cache of this name"},
		"a misspelled name, off":           {"sglang_jti", &RuntimeCache{Enabled: ptr.To(false)}, "there is no built-in cache of this name"},
		"other variables only":             {"newlib", &RuntimeCache{Env: map[string]string{"A": "1"}}, "there is no built-in cache of this name"},
		"nothing about a built-in one":     {"sglang", &RuntimeCache{}, "folderEnv must name the variable"},
		"a variable for a built-in one":    {"sglang", &RuntimeCache{Enabled: ptr.To(true), Env: map[string]string{"A": "1"}}, "folderEnv must name the variable"},
		"a built-in one at HOME":           {"sglang", &RuntimeCache{FolderEnv: "HOME"}, "hides the models and tokens"},
		"a path":                           {"a/b", good(), "one folder of the cache path"},
		"the parent folder":                {"..", good(), "one folder of the cache path"},
		"a hidden folder":                  {".newlib", good(), "one folder of the cache path"},
		"no folder":                        {"", good(), "one folder of the cache path"},
		"a folder of vLLM":                 {"torch_compile_cache", good(), "vLLM keeps something else"},
		"a folder that captures skip":      {"huggingface", good(), "captures leave out"},
		"a model that captures skip":       {"models--qwen", good(), "captures leave out"},
		"a name of unfinished files":       {"newlib.tmp", good(), "captures leave out"},
		"another name of them":             {"newlib.tmp-1", good(), "captures leave out"},
		"not a variable":                   {"newlib", &RuntimeCache{FolderEnv: "NEWLIB-DIR"}, `"NEWLIB-DIR" is not the name of a variable`},
		"not a variable to set":            {"newlib", &RuntimeCache{FolderEnv: "A", Env: map[string]string{"B=1": ""}}, "is not the name of a variable"},
		"the cache path":                   {"newlib", &RuntimeCache{FolderEnv: "VLLM_CACHE_ROOT"}, "VLLM_CACHE_ROOT cannot be set"},
		"HOME as another variable":         {"newlib", &RuntimeCache{FolderEnv: "A", Env: map[string]string{"HOME": "/tmp"}}, "HOME cannot be set"},
		"the folder variable twice":        {"newlib", &RuntimeCache{FolderEnv: "A", Env: map[string]string{"A": "/tmp"}}, "env must not set A"},
		"the variable of another entry":    {"newlib", &RuntimeCache{FolderEnv: "FIRST_CACHE_DIR"}, "first also sets FIRST_CACHE_DIR"},
		"the switch of another entry":      {"newlib", &RuntimeCache{FolderEnv: "A", Env: map[string]string{"FIRST_CACHE": "0"}}, "first also sets FIRST_CACHE"},
		"sets the folder of another":       {"newlib", &RuntimeCache{FolderEnv: "A", Env: map[string]string{"FIRST_CACHE_DIR": "/tmp"}}, "first also sets FIRST_CACHE_DIR"},
		"at the switch of another entry":   {"newlib", &RuntimeCache{FolderEnv: "FIRST_CACHE"}, "first also sets FIRST_CACHE"},
		"a built-in one, where another is": {"sglang", &RuntimeCache{FolderEnv: "FIRST_CACHE_DIR"}, "first also sets FIRST_CACHE_DIR"},
	} {
		t.Run(name, func(t *testing.T) {
			configured := map[string]*RuntimeCache{
				"first":    {FolderEnv: "FIRST_CACHE_DIR", Env: map[string]string{"FIRST_CACHE": "1"}},
				"tilelang": {Enabled: ptr.To(false)},
				"zlast":    {FolderEnv: "ZLAST_CACHE_DIR"},
			}
			without, problems := ResolveCacheFolders(configured)
			require.Empty(t, problems)
			require.Len(t, without, len(BuiltInCacheFolders())+1)

			configured[test.folder] = test.entry
			folders, problems := ResolveCacheFolders(configured)
			require.Equal(t, without, folders)
			require.Len(t, problems, 1)
			require.True(t, strings.HasPrefix(problems[0], "kernelcache.runtimeCaches."+test.folder+" has no effect: "), problems[0])
			require.Contains(t, problems[0], test.want)
		})
	}
}

// Every wrong entry is named, in the same order each time: the webhook puts them in one event.
func TestResolveCacheFoldersNamesEveryWrongEntry(t *testing.T) {
	configured := map[string]*RuntimeCache{
		"d": {}, "c": {FolderEnv: "HOME"}, "b": {FolderEnv: "A"}, "a": {FolderEnv: "A"}, "e": {FolderEnv: "HOME", Env: map[string]string{"A": "1"}},
	}
	folders, problems := ResolveCacheFolders(configured)
	require.Equal(t, append(BuiltInCacheFolders(), CacheFolder{Env: "A", Folder: "a"}), folders)
	require.Equal(t, []string{
		"kernelcache.runtimeCaches.b has no effect: a also sets A",
		"kernelcache.runtimeCaches.c has no effect: HOME cannot be set: it hides the models and tokens of Hugging Face from the runtime",
		"kernelcache.runtimeCaches.d has no effect: there is no built-in cache of this name, so folderEnv must name the variable that places the cache",
		"kernelcache.runtimeCaches.e has no effect: HOME cannot be set: it hides the models and tokens of Hugging Face from the runtime",
	}, problems)
}

// The built-in caches pass the checks of the ones that users add.
func TestBuiltInCacheFoldersAreValid(t *testing.T) {
	configured := map[string]*RuntimeCache{}
	for _, cache := range BuiltInCacheFolders() {
		configured[cache.Folder] = &RuntimeCache{FolderEnv: cache.Env, Env: cache.Set}
	}
	resolved, problems := ResolveCacheFolders(configured)
	require.Empty(t, problems)
	require.ElementsMatch(t, BuiltInCacheFolders(), resolved)
}

func TestPinCacheEnvironmentOfAddedCaches(t *testing.T) {
	caches, problems := ResolveCacheFolders(map[string]*RuntimeCache{
		"newlib": {FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "1", "NEWLIB_CACHE_MODE": "disk"}},
	})
	require.Empty(t, problems)
	added := func(env ...corev1.EnvVar) []corev1.EnvVar {
		container := &corev1.Container{Env: env}
		PinCacheEnvironment(container, caches, defaultOCIPath, "/cache")
		pinned := slices.Clone(container.Env)
		// Pods with a cache for each of several GPU models get the variables once.
		PinCacheEnvironment(container, caches, defaultOCIPath, "/cache")
		require.Equal(t, pinned, container.Env)
		return slices.DeleteFunc(pinned, func(variable corev1.EnvVar) bool {
			return !regexp.MustCompile("^NEWLIB").MatchString(variable.Name)
		})
	}
	require.Equal(t, []corev1.EnvVar{
		{Name: "NEWLIB_CACHE_DIR", Value: "/cache/newlib"}, {Name: "NEWLIB_CACHE", Value: "1"}, {Name: "NEWLIB_CACHE_MODE", Value: "disk"},
	}, added())
	// A container that turns the cache off itself keeps it off.
	require.Equal(t, []corev1.EnvVar{
		{Name: "NEWLIB_CACHE", Value: "0"}, {Name: "NEWLIB_CACHE_DIR", Value: "/cache/newlib"}, {Name: "NEWLIB_CACHE_MODE", Value: "disk"},
	}, added(corev1.EnvVar{Name: "NEWLIB_CACHE", Value: "0"}))
	// One that places it itself gets none of its variables.
	own := corev1.EnvVar{Name: "NEWLIB_CACHE_DIR", Value: "/elsewhere"}
	require.Equal(t, []corev1.EnvVar{own}, added(own))
}

// A capture drops a folder that snapshot.LeftOut names, so no cache may go there. mcv is another
// module, so this reads its source.
func TestLeftOutFoldersAreThoseOfTheCapture(t *testing.T) {
	source, err := os.ReadFile("../../kernelcache/mcv/pkg/snapshot/leftout.go")
	require.NoError(t, err)
	var folders []string
	for _, pattern := range []string{`directory == "([^"]+)"`, `"(paged_experts|model_streamer|ple)"`} {
		for _, match := range regexp.MustCompile(pattern).FindAllSubmatch(source, -1) {
			folders = append(folders, string(match[1]))
		}
	}
	require.ElementsMatch(t, leftOutFolders, folders)
	list := regexp.MustCompile(`modelData = \[\]string\{([^}]*)\}`).FindSubmatch(source)
	require.NotNil(t, list)
	require.Len(t, regexp.MustCompile(`"[^"]+"`).FindAll(list[1], -1), 3, "SGLang has another data folder: add it to leftOutFolders and to values.schema.json")
	matches := regexp.MustCompile(`HasPrefix\(directory, "([^"]+)"\)`).FindAllSubmatch(source, -1)
	prefixes := make([]string, 0, len(matches))
	for _, match := range matches {
		prefixes = append(prefixes, string(match[1]))
	}
	require.ElementsMatch(t, leftOutPrefixes, prefixes)
	unfinished := regexp.MustCompile("unfinished = regexp\\.MustCompile\\(`([^`]+)`").FindSubmatch(source)
	require.NotNil(t, unfinished)
	// The other names that it matches start with a dot, or are Humming's.
	require.Equal(t, `^\.staging(-|$)|^kernel_tmp\.cubin$|`+unfinishedFolderPattern.String(), string(unfinished[1]))
}

// Helm refuses the same names as the controller, from the chart's schema.
func TestTheChartRefusesTheSameNames(t *testing.T) {
	raw, err := os.ReadFile("../../charts/localmodelcache/values.schema.json")
	require.NoError(t, err)
	schema := struct {
		Definitions struct {
			Variable struct {
				Pattern string `json:"pattern"`
				Not     struct {
					Enum []string `json:"enum"`
				} `json:"not"`
			} `json:"variable"`
			TakenFolder struct {
				AnyOf []struct {
					Enum    []string `json:"enum"`
					Pattern string   `json:"pattern"`
				} `json:"anyOf"`
			} `json:"takenFolder"`
		} `json:"definitions"`
	}{}
	require.NoError(t, json.Unmarshal(raw, &schema))
	require.ElementsMatch(t, slices.Collect(maps.Keys(refusedCacheEnvs)), schema.Definitions.Variable.Not.Enum)
	require.Equal(t, envNamePattern.String(), schema.Definitions.Variable.Pattern)
	require.Len(t, schema.Definitions.TakenFolder.AnyOf, 3)
	require.ElementsMatch(t, append(slices.Clone(vllmCacheFolders), leftOutFolders...), schema.Definitions.TakenFolder.AnyOf[0].Enum)
	for _, prefix := range leftOutPrefixes {
		require.Regexp(t, schema.Definitions.TakenFolder.AnyOf[1].Pattern, prefix+"model")
	}
	require.Equal(t, unfinishedFolderPattern.String(), schema.Definitions.TakenFolder.AnyOf[2].Pattern)
	require.Contains(t, string(raw), `"`+cacheFolderPattern.String()+`"`)
}
