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

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
)

const (
	vllmCacheRootEnv = "VLLM_CACHE_ROOT"
	// defaultVLLMCachePath is where the webhook mounts the cache, and points vLLM to, when the
	// runtime sets no VLLM_CACHE_ROOT. It is not vLLM's own default under HOME: images often
	// make /root 0700, which keeps out the non-root UID that OpenShift runs them as.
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

	for _, env := range container.Env {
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

// PinVLLMCacheRoot points vLLM at the vLLM cache path that the kernel cache mounts. Without
// VLLM_CACHE_ROOT, vLLM derives its cache from HOME, which the image or the platform sets
// (OpenShift runs images with HOME=/), and would write beside the mount. A value the container
// sets itself is kept.
func PinVLLMCacheRoot(container *corev1.Container, ociPath, containerPath string) {
	if ociPath != defaultOCIPath {
		return
	}
	for _, env := range container.Env {
		if env.Name == vllmCacheRootEnv {
			return
		}
	}
	container.Env = append(container.Env, corev1.EnvVar{Name: vllmCacheRootEnv, Value: containerPath})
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
