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
package captureconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

func checkCache(name string) CheckCache {
	return CheckCache{
		KernelCache:   "team/" + name,
		Volume:        "kernel-cache-source-0",
		Path:          "io.vllm.cache",
		ContainerName: "vllm",
		CacheVolume:   Volume{Name: "kernel-cache-runtime-0"},
	}
}

func TestCheckSettingsTravelInTheLinker(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: gpumodel.LinkerContainerName}}}}
	_, found, err := CheckOf(pod)
	require.NoError(t, err)
	require.False(t, found)

	linker := &pod.Spec.InitContainers[0]
	require.NoError(t, AddCheckCache(linker, checkCache("l4")))
	require.NoError(t, AddCheckCache(linker, checkCache("t4")))
	require.NoError(t, AddCheckCache(linker, checkCache("t4")), "a cache is listed once")
	require.Len(t, linker.Env, 1)

	check, found, err := CheckOf(pod)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []CheckCache{checkCache("l4"), checkCache("t4")}, check.Caches)
	cache, found := check.Cache("team/t4")
	require.True(t, found)
	require.Equal(t, checkCache("t4"), cache)
	_, found = check.Cache("team/a100")
	require.False(t, found)
}

func TestCheckSettingsAreValidated(t *testing.T) {
	for name, change := range map[string]func(*CheckCache){
		"no cache":                   func(cache *CheckCache) { cache.KernelCache = "" },
		"no volume":                  func(cache *CheckCache) { cache.Volume = "" },
		"no container":               func(cache *CheckCache) { cache.ContainerName = "" },
		"no cache volume":            func(cache *CheckCache) { cache.CacheVolume.Name = "" },
		"a path out of the image":    func(cache *CheckCache) { cache.Path = "../etc" },
		"an absolute path":           func(cache *CheckCache) { cache.Path = "/etc" },
		"a folder out of the volume": func(cache *CheckCache) { cache.CacheVolume.SubPath = "../a" },
	} {
		t.Run(name, func(t *testing.T) {
			cache := checkCache("l4")
			change(&cache)
			require.Error(t, AddCheckCache(&corev1.Container{}, cache))
			pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{
				Name: gpumodel.LinkerContainerName,
				Env:  []corev1.EnvVar{{Name: CheckEnv, Value: `{"version":1,"caches":[{"kernelCache":"team/l4","volume":"v","path":"../a","containerName":"vllm","cacheVolume":{"name":"c"}}]}`}},
			}}}}
			_, found, err := CheckOf(pod)
			require.True(t, found)
			require.Error(t, err)
		})
	}
	pod := &corev1.Pod{Spec: corev1.PodSpec{InitContainers: []corev1.Container{{
		Name: gpumodel.LinkerContainerName, Env: []corev1.EnvVar{{Name: CheckEnv, Value: `{"version":2,"caches":[]}`}},
	}}}}
	_, _, err := CheckOf(pod)
	require.ErrorContains(t, err, "version")
}
