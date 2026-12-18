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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	// CheckEnv carries the check settings of a Pod in the environment of its linker: what the
	// controller needs to check, once the runtime is ready, whether the runtime used the cache that
	// the linker loaded.
	CheckEnv = "KERNEL_CACHE_CHECK"
	// CheckVersion is the version of the check settings' JSON.
	CheckVersion = 1

	// CheckModeEnv makes the capture image run the check.
	CheckModeEnv = "MCV_CHECK_MODE"
	// CheckConfigEnv contains the JSON configuration of the check container.
	CheckConfigEnv = "MCV_CHECK_CONFIG"
	// CheckConfigVersion is the version of CheckConfig's JSON.
	CheckConfigVersion = 1
)

// Check holds the check settings of the caches that a Pod mounts.
type Check struct {
	Version int          `json:"version"`
	Caches  []CheckCache `json:"caches"`
}

// CheckCache is a cache that a Pod mounts, and where the runtime finds it.
type CheckCache struct {
	// KernelCache is the namespace and name of the cache, as the linker's decision names it.
	KernelCache string `json:"kernelCache"`
	// Volume is the image volume of the cache, and Path the folder in it that the linker links
	// into the runtime's cache folder.
	Volume string `json:"volume"`
	Path   string `json:"path"`
	// ContainerName is the runtime container.
	ContainerName string `json:"containerName"`
	// CacheVolume is the runtime's cache folder: the Pod volume and the folder of it that the
	// runtime mounts.
	CacheVolume Volume `json:"cacheVolume"`
}

// CheckConfig is the configuration of the check container.
type CheckConfig struct {
	Version int `json:"version"`
	// CacheDir is the runtime's cache folder, and SourceDir the folder of the cache that the linker
	// linked into it.
	CacheDir  string `json:"cacheDir"`
	SourceDir string `json:"sourceDir"`
}

// Cache returns the settings of a cache that the Pod mounts.
func (c Check) Cache(kernelCache string) (CheckCache, bool) {
	index := slices.IndexFunc(c.Caches, func(cache CheckCache) bool { return cache.KernelCache == kernelCache })
	if index < 0 {
		return CheckCache{}, false
	}
	return c.Caches[index], true
}

// AddCheckCache adds a cache to the check settings that the linker carries.
func AddCheckCache(linker *corev1.Container, cache CheckCache) error {
	if err := validateCheckCache(cache); err != nil {
		return fmt.Errorf("check settings: %w", err)
	}
	check := Check{Version: CheckVersion}
	index := slices.IndexFunc(linker.Env, func(env corev1.EnvVar) bool { return env.Name == CheckEnv })
	if index >= 0 {
		var err error
		if check, err = parseCheck(linker.Env[index].Value); err != nil {
			return err
		}
	}
	if _, found := check.Cache(cache.KernelCache); found {
		return nil
	}
	check.Caches = append(check.Caches, cache)
	data, err := json.Marshal(check)
	if err != nil {
		return fmt.Errorf("check settings: %w", err)
	}
	if index < 0 {
		linker.Env = append(linker.Env, corev1.EnvVar{Name: CheckEnv, Value: string(data)})
	} else {
		linker.Env[index].Value = string(data)
	}
	return nil
}

// CheckOf returns the check settings of a Pod, which only its linker carries. found is false for a
// Pod that the controller does not check.
func CheckOf(pod *corev1.Pod) (check Check, found bool, err error) {
	for _, container := range pod.Spec.InitContainers {
		if container.Name != gpumodel.LinkerContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == CheckEnv {
				check, err := parseCheck(env.Value)
				return check, true, err
			}
		}
	}
	return Check{}, false, nil
}

func parseCheck(value string) (Check, error) {
	var check Check
	if err := decode(value, &check); err != nil {
		return check, fmt.Errorf("check settings: %w", err)
	}
	if check.Version != CheckVersion {
		return check, fmt.Errorf("check settings: unsupported version %d", check.Version)
	}
	for _, cache := range check.Caches {
		if err := validateCheckCache(cache); err != nil {
			return check, fmt.Errorf("check settings: %w", err)
		}
	}
	return check, nil
}

func validateCheckCache(cache CheckCache) error {
	switch {
	case cache.KernelCache == "":
		return errors.New("kernelCache is required")
	case cache.Volume == "" || cache.CacheVolume.Name == "":
		return errors.New("the volumes of the cache and of the runtime's cache folder are required")
	case cache.ContainerName == "":
		return errors.New("containerName is required")
	case !inside(cache.Path) || path.Clean(cache.Path) == ".":
		return fmt.Errorf("path %q must be a folder inside the image", cache.Path)
	case cache.CacheVolume.SubPath != "" && !inside(cache.CacheVolume.SubPath):
		return fmt.Errorf("subPath %q must be a folder inside the volume", cache.CacheVolume.SubPath)
	}
	return nil
}

// inside reports whether a relative path stays inside the folder that it is relative to.
func inside(relative string) bool {
	clean := path.Clean(relative)
	return relative != "" && !path.IsAbs(relative) && clean != ".." && !strings.HasPrefix(clean, "../")
}
