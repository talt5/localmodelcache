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

package testing

import (
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

const runtimeCachesValue = "localmodelcache.kernelcache.runtimeCaches"

// The chart passes the caches of the values on, next to the built-in ones, which are not in the
// values: no way of upgrading a release keeps old ones.
func TestChartRuntimeCaches(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	builtIn := kernelcache.BuiltInCacheFolders()
	added := kernelcache.CacheFolder{Env: "NEWLIB_CACHE_DIR", Folder: "newlib"}
	for name, test := range map[string]struct {
		sets []string
		want []kernelcache.CacheFolder
	}{
		"default": {want: builtIn},
		// helm upgrade --reuse-values from a release without the value.
		"no value": {sets: []string{runtimeCachesValue + "=null"}, want: builtIn},
		"added":    {sets: []string{runtimeCachesValue + ".newlib.folderEnv=NEWLIB_CACHE_DIR"}, want: append(kernelcache.BuiltInCacheFolders(), added)},
		"added, and taken away by a later file": {
			sets: []string{runtimeCachesValue + ".newlib.folderEnv=NEWLIB_CACHE_DIR", runtimeCachesValue + ".newlib=null"}, want: builtIn,
		},
		"a built-in one off": {sets: []string{runtimeCachesValue + "." + builtIn[0].Folder + ".enabled=false"}, want: builtIn[1:]},
	} {
		t.Run(name, func(t *testing.T) {
			configMap := &corev1.ConfigMap{}
			require.True(t, findObject(t, renderInNamespace(t, helm, constants.SystemNamespace, test.sets...), "ConfigMap", "localmodelcache-config", configMap))
			config, err := kernelcacheconfig.NewKernelCacheConfig(configMap)
			require.NoError(t, err)
			require.Equal(t, test.want, config.CacheFolders())
		})
	}
}

// Helm refuses the entries that the controller would refuse, before they reach the cluster: the
// controller cannot use a ConfigMap with a wrong one, and every Pod would start without its cache.
func TestChartRefusesWrongRuntimeCaches(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	for name, test := range map[string]struct{ entries, want string }{
		"a wrong field":         {`{"newlib": {"folderenv": "NEWLIB_CACHE_DIR"}}`, "folderenv"},
		"no variable":           {`{"newlib": {}}`, "newlib"},
		"a refused variable":    {`{"newlib": {"folderEnv": "HOME"}}`, "folderEnv"},
		"a refused other one":   {`{"newlib": {"folderEnv": "A", "env": {"HOME": "/tmp"}}}`, "HOME"},
		"a folder of vLLM":      {`{"torch_compile_cache": {"folderEnv": "A"}}`, "torch_compile_cache"},
		"a model's folder":      {`{"models--qwen": {"folderEnv": "A"}}`, "models--qwen"},
		"a path":                {`{"a/b": {"folderEnv": "A"}}`, "a/b"},
		"a number for a string": {`{"newlib": {"folderEnv": "A", "env": {"B": 1}}}`, "string"},
		"a list":                {`[{"folderEnv": "A"}]`, "runtimeCaches"},
	} {
		t.Run(name, func(t *testing.T) {
			command := exec.CommandContext(t.Context(), helm, "template", "localmodelcache", "../../charts/localmodelcache", "--set-json", runtimeCachesValue+"="+test.entries) // #nosec G204 -- fixed arguments
			output, err := command.CombinedOutput()
			require.Error(t, err, "helm took %s", test.entries)
			require.Contains(t, string(output), test.want)
		})
	}
}

// Each release brings the built-in caches up to date with vLLM and SGLang: see docs/development.md.
// The compatibility list names the versions that this release was tested with, so their caches must
// have been reviewed.
func TestRuntimeCachesAreReviewed(t *testing.T) {
	raw, err := os.ReadFile("../../hack/release-check/runtime-caches.json")
	require.NoError(t, err)
	decisions := struct {
		Reviewed  map[string]string `json:"reviewed"`
		LeftAlone []struct {
			Reason    string   `json:"reason"`
			Variables []string `json:"variables"`
		} `json:"leftAlone"`
	}{}
	require.NoError(t, json.Unmarshal(raw, &decisions))
	left := map[string]bool{}
	for _, group := range decisions.LeftAlone {
		require.NotEmpty(t, group.Reason)
		for _, variable := range group.Variables {
			require.False(t, left[variable], "%s is listed twice", variable)
			left[variable] = true
		}
	}
	for _, cache := range kernelcache.BuiltInCacheFolders() {
		require.False(t, left[cache.Env], "%s is a built-in cache, and runtime-caches.json leaves it alone", cache.Env)
	}

	readme, err := os.ReadFile("../../README.md")
	require.NoError(t, err)
	number := func(version string) (parts [3]int) {
		for index, part := range strings.SplitN(version, ".", 3) {
			parts[index], err = strconv.Atoi(part)
			require.NoError(t, err, version)
		}
		return parts
	}
	for row, runtime := range map[string]string{"vLLM": "vllm", "SGLang": "sglang"} {
		tested := regexp.MustCompile(`(?m)^\| ` + row + ` \|[^|]*\| (\d+\.\d+\.\d+)`).FindStringSubmatch(string(readme))
		require.NotNil(t, tested, "the compatibility list in README.md names no tested version of %s", row)
		reviewed, want := number(decisions.Reviewed[runtime]), number(tested[1])
		older := false
		for index := range want {
			if reviewed[index] != want[index] {
				older = reviewed[index] < want[index]
				break
			}
		}
		require.False(t, older, "the caches of %s %s are not reviewed, only those of %s: see hack/release-check/README.md", row, tested[1], decisions.Reviewed[runtime])
	}
}

// The documentation names every cache that the webhook moves by default, with its folder.
func TestBuiltInCachesAreDocumented(t *testing.T) {
	page, err := os.ReadFile("../../docs/kernel-cache.md")
	require.NoError(t, err)
	for _, cache := range kernelcache.BuiltInCacheFolders() {
		require.Contains(t, string(page), "| `"+cache.Env+"` | `"+cache.Folder+"` | ")
	}
}
