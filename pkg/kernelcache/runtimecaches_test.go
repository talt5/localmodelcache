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
			// A later release may no longer have the cache that an entry turned off.
			name:       "turns off a cache that does not exist",
			configured: map[string]*RuntimeCache{"gone": {Enabled: ptr.To(false)}},
			want:       builtIn(),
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
			// Helm leaves a null for an entry that a later values file takes away.
			name:       "ignores null",
			configured: map[string]*RuntimeCache{"newlib": nil},
			want:       builtIn(),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := ResolveCacheFolders(test.configured)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
			require.Equal(t, runtimeCacheFolders, BuiltInCacheFolders(), "the built-in caches changed")
		})
	}
}

func TestResolveCacheFoldersRefuses(t *testing.T) {
	good := func() *RuntimeCache { return &RuntimeCache{FolderEnv: "NEWLIB_CACHE_DIR"} }
	tests := map[string]struct {
		configured map[string]*RuntimeCache
		want       string
	}{
		"no variable":                  {map[string]*RuntimeCache{"newlib": {}}, "newlib: folderEnv must name the variable"},
		"on, without a variable":       {map[string]*RuntimeCache{"newlib": {Enabled: ptr.To(true)}}, "folderEnv must name the variable"},
		"a path":                       {map[string]*RuntimeCache{"a/b": good()}, "one folder of the cache path"},
		"the parent folder":            {map[string]*RuntimeCache{"..": good()}, "one folder of the cache path"},
		"a hidden folder":              {map[string]*RuntimeCache{".newlib": good()}, "one folder of the cache path"},
		"no folder":                    {map[string]*RuntimeCache{"": good()}, "one folder of the cache path"},
		"a folder of vLLM":             {map[string]*RuntimeCache{"torch_compile_cache": good()}, "vLLM keeps something else"},
		"a folder that captures skip":  {map[string]*RuntimeCache{"huggingface": good()}, "captures leave out"},
		"a model that captures skip":   {map[string]*RuntimeCache{"models--qwen": good()}, "captures leave out"},
		"not a variable":               {map[string]*RuntimeCache{"newlib": {FolderEnv: "NEWLIB-DIR"}}, `"NEWLIB-DIR" is not the name of a variable`},
		"not a variable to set":        {map[string]*RuntimeCache{"newlib": {FolderEnv: "A", Env: map[string]string{"B=1": ""}}}, "is not the name of a variable"},
		"the cache path":               {map[string]*RuntimeCache{"newlib": {FolderEnv: "VLLM_CACHE_ROOT"}}, "VLLM_CACHE_ROOT cannot be set"},
		"HOME":                         {map[string]*RuntimeCache{"home": {FolderEnv: "HOME"}}, "hides the models and tokens"},
		"HOME as another variable":     {map[string]*RuntimeCache{"newlib": {FolderEnv: "A", Env: map[string]string{"HOME": "/tmp"}}}, "HOME cannot be set"},
		"the folder variable twice":    {map[string]*RuntimeCache{"newlib": {FolderEnv: "A", Env: map[string]string{"A": "/tmp"}}}, "env must not set A"},
		"a variable of two entries":    {map[string]*RuntimeCache{"a": {FolderEnv: "A"}, "b": {FolderEnv: "A"}}, "runtimeCaches.b: a also sets A"},
		"another variable of two":      {map[string]*RuntimeCache{"a": {FolderEnv: "A", Env: map[string]string{"ON": "1"}}, "b": {FolderEnv: "B", Env: map[string]string{"ON": "1"}}}, "runtimeCaches.b: a also sets ON"},
		"a variable set and pointed":   {map[string]*RuntimeCache{"a": {FolderEnv: "A"}, "b": {FolderEnv: "B", Env: map[string]string{"A": "1"}}}, "runtimeCaches.b: a also sets A"},
		"a good entry next to a wrong": {map[string]*RuntimeCache{"a": good(), "b": {}}, "runtimeCaches.b"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := ResolveCacheFolders(test.configured)
			require.ErrorContains(t, err, test.want)
		})
	}
}

// The built-in caches pass the checks of the ones that users add.
func TestBuiltInCacheFoldersAreValid(t *testing.T) {
	configured := map[string]*RuntimeCache{}
	for _, cache := range BuiltInCacheFolders() {
		configured[cache.Folder] = &RuntimeCache{FolderEnv: cache.Env, Env: cache.Set}
	}
	resolved, err := ResolveCacheFolders(configured)
	require.NoError(t, err)
	require.ElementsMatch(t, BuiltInCacheFolders(), resolved)
}

func TestPinCacheEnvironmentOfAddedCaches(t *testing.T) {
	caches, err := ResolveCacheFolders(map[string]*RuntimeCache{
		"newlib": {FolderEnv: "NEWLIB_CACHE_DIR", Env: map[string]string{"NEWLIB_CACHE": "1", "NEWLIB_CACHE_MODE": "disk"}},
	})
	require.NoError(t, err)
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
	require.Len(t, schema.Definitions.TakenFolder.AnyOf, 2)
	require.ElementsMatch(t, append(slices.Clone(vllmCacheFolders), leftOutFolders...), schema.Definitions.TakenFolder.AnyOf[0].Enum)
	for _, prefix := range leftOutPrefixes {
		require.Regexp(t, schema.Definitions.TakenFolder.AnyOf[1].Pattern, prefix+"model")
	}
	require.Contains(t, string(raw), `"`+cacheFolderPattern.String()+`"`)
}
