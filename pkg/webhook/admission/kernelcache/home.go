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
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/podconfig"
)

// kernelCacheHomeMountPath is where the linker mounts the parent of a cache path in HOME, so that
// the kubelet makes it.
const kernelCacheHomeMountPath = "/var/run/gkm/home-cache"

// homeCache is where the HOME that a runtime container sets puts the cache path.
type homeCache struct {
	// path is vLLM's own default, the folder .cache/vllm of HOME. It is empty when the container
	// sets no HOME, or one that the webhook cannot read.
	path string
	// problem says why the cache path cannot be there, and what to do about it. It is empty when it
	// can, and when the container sets no HOME.
	problem string
	// mounted reports whether the container has a volume where the cache path would be: at HOME, above
	// it, or in the folders below. Then its owner may look for the kernels there.
	mounted bool
	// parent mounts the folder .cache of the volume that the container has at HOME. The linker needs
	// it: the kubelet makes the folder of a subPath with the mode of the volume, which every user
	// can write to, before the container runtime makes it as root for the mount below it.
	parent *corev1.VolumeMount
}

// homeCacheOf returns where the HOME of a runtime container puts the cache path. A mount there must
// not take anything away from the runtime. The container runtime makes the folders that a mount
// lacks as root, so where .cache is missing, a user other than root could write nothing but the
// kernel cache to it, and the runtime would fail to download a model or to load its code. The
// webhook sees neither the image's user nor its files, so the cache path only follows HOME when the
// Pod shows that .cache stays writable. It never goes into a volume that outlives the Pod, where the
// folder that the mount needs would stay behind.
func homeCacheOf(podSpec *corev1.PodSpec, container *corev1.Container) homeCache {
	home, found := lastEnv(container, "HOME")
	switch {
	case !found || (home.ValueFrom == nil && home.Value == ""):
		return homeCache{}
	case home.ValueFrom != nil || strings.Contains(home.Value, "$"):
		return homeCache{problem: "the webhook cannot read a HOME that comes from elsewhere. Set it to a plain path"}
	case !path.IsAbs(home.Value):
		return homeCache{problem: fmt.Sprintf("HOME %q is not an absolute path", home.Value)}
	}
	parent := path.Join(home.Value, ".cache")
	cache := homeCache{path: path.Join(parent, "vllm")}
	// holder is the innermost mount that the cache path is in or at, and below one in the cache path.
	var holder, below *corev1.VolumeMount
	beside := false
	for index := range container.VolumeMounts {
		mount := &container.VolumeMounts[index]
		mountPath := path.Clean(mount.MountPath)
		switch {
		case isBelow(mountPath, cache.path):
			below = mount
		case mountPath == cache.path || isBelow(cache.path, mountPath):
			if holder == nil || len(mountPath) > len(path.Clean(holder.MountPath)) {
				holder = mount
			}
		case isBelow(mountPath, parent):
			beside = true
		}
	}
	cache.mounted = holder != nil || below != nil
	if _, found := lastEnv(container, "XDG_CACHE_HOME"); found {
		cache.problem = "the container also sets XDG_CACHE_HOME, which vLLM prefers to HOME"
		return cache
	}
	// The folder would be missing, and a user other than root could not make it.
	if use := kernelcacheutil.DefaultPathUse(container); use != "" {
		cache.problem = fmt.Sprintf("its %s uses that path. Remove it, or have it use %s", use, cache.path)
		return cache
	}
	if below != nil {
		cache.problem = fmt.Sprintf("volume %q is mounted below %s", below.Name, cache.path)
		return cache
	}
	if holder == nil {
		user, _ := podconfig.RuntimeUser(&corev1.Pod{Spec: *podSpec}, container)
		// With another mount in .cache, the container runtime makes .cache as root either way.
		if !beside && (user == nil || *user != 0) {
			cache.problem = fmt.Sprintf("a mount there can make %s read-only for a user other than root", parent)
		}
		return cache
	}

	holderPath := path.Clean(holder.MountPath)
	switch volume := slices.IndexFunc(podSpec.Volumes, func(volume corev1.Volume) bool { return volume.Name == holder.Name }); {
	case volume < 0 || podSpec.Volumes[volume].EmptyDir == nil:
		cache.problem = fmt.Sprintf("volume %q at %s is not an emptyDir. Mount an emptyDir at %s", holder.Name, holderPath, parent)
		return cache
	case holder.ReadOnly || holder.SubPathExpr != "":
		cache.problem = fmt.Sprintf("volume %q at %s is read-only or uses subPathExpr", holder.Name, holderPath)
		return cache
	}
	if holderPath == cache.path || holderPath == parent {
		return cache
	}
	// An init container may expect HOME without a .cache, or put its own there.
	for _, init := range podSpec.InitContainers {
		if init.Name != kernelCacheLinkerName && slices.ContainsFunc(init.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.Name == holder.Name }) {
			cache.problem = fmt.Sprintf("init container %q also uses volume %q at %s. Mount an emptyDir at %s", init.Name, holder.Name, holderPath, parent)
			return cache
		}
	}
	cache.parent = &corev1.VolumeMount{
		Name:      holder.Name,
		MountPath: kernelCacheHomeMountPath,
		SubPath:   path.Join(holder.SubPath, strings.TrimPrefix(parent, strings.TrimSuffix(holderPath, "/")+"/")),
	}
	return cache
}

// holds reports whether the cache path that follows HOME may be in a mount of the container.
func (c homeCache) holds(mount corev1.VolumeMount, cachePath string) bool {
	return c.problem == "" && c.path != "" && cachePath == c.path && isBelow(cachePath, path.Clean(mount.MountPath))
}

// prepareParent has the linker mount the parent of the cache path, if the cache path follows HOME
// into a volume that may lack it.
func (c homeCache) prepareParent(linker *corev1.Container, cachePath string) error {
	if c.parent == nil || cachePath != c.path {
		return nil
	}
	return addKernelCacheVolumeMount(linker, *c.parent, false)
}

// resolveCachePath resolves the path of a cache that a Pod captures: the one that is asked for, the
// runtime's VLLM_CACHE_ROOT, the one that its HOME gives, or the default.
func resolveCachePath(podSpec *corev1.PodSpec, container *corev1.Container, cachePath v1alpha1.KernelCachePath) (string, error) {
	if cachePath.ContainerPath == "" && kernelcacheutil.IsVLLMCache(cachePath.OCIPath) && !kernelcacheutil.SetsCacheRoot(container) {
		if home := homeCacheOf(podSpec, container); home.path != "" && home.problem == "" {
			return home.path, nil
		}
	}
	return kernelcacheutil.ResolveContainerPath(container, cachePath.ContainerPath)
}

// resolveConsumerCachePath resolves where a Pod gets a cache. A cache that was captured in HOME goes
// to the default path in a Pod whose HOME cannot hold it, such as one without the first Pod's
// volume, which the identity of a cache does not count.
func resolveConsumerCachePath(podSpec *corev1.PodSpec, container *corev1.Container, cachePath v1alpha1.KernelCachePath) (string, error) {
	recorded := cachePath.ContainerPath
	if home := homeCacheOf(podSpec, container); home.problem != "" && recorded == home.path && kernelcacheutil.IsVLLMCache(cachePath.OCIPath) {
		recorded = ""
	}
	return kernelcacheutil.ResolveConsumerContainerPath(container, cachePath.OCIPath, recorded)
}

// homeWarning says why the cache path of a container that sets HOME is the default one, so that its
// owner does not look for the kernels in the volume that it has there. Without one, the cache is as
// good at the default path. admitted is the Pod as it was admitted, and container its runtime
// container as the webhook changed it.
func homeWarning(admitted *corev1.Pod, container *corev1.Container) string {
	index := findContainerIndex(admitted.Spec.Containers, container.Name)
	if index < 0 || kernelcacheutil.SetsCacheRoot(&admitted.Spec.Containers[index]) || !kernelcacheutil.SetsCacheRoot(container) {
		return ""
	}
	home := homeCacheOf(&admitted.Spec, &admitted.Spec.Containers[index])
	if home.problem == "" || (home.path != "" && !home.mounted) {
		return ""
	}
	defaultPath, err := kernelcacheutil.ResolveContainerPath(&admitted.Spec.Containers[index], "")
	if err != nil {
		return ""
	}
	if cachePath, err := kernelcacheutil.ResolveContainerPath(container, ""); err != nil || cachePath != defaultPath {
		return ""
	}
	return fmt.Sprintf("kernel cache: container %q sets HOME, but its cache path stays %s: %s. To keep it there without this warning, set VLLM_CACHE_ROOT to %s",
		container.Name, defaultPath, home.problem, defaultPath)
}

// lastEnv returns a variable that a container sets itself, the last one if it sets it twice, as the
// kubelet does.
func lastEnv(container *corev1.Container, name string) (corev1.EnvVar, bool) {
	for _, variable := range slices.Backward(container.Env) {
		if variable.Name == name {
			return variable, true
		}
	}
	return corev1.EnvVar{}, false
}

// isBelow reports whether a clean path is inside a folder, and not the folder itself.
func isBelow(name, folder string) bool {
	return name != folder && strings.HasPrefix(name, strings.TrimSuffix(folder, "/")+"/")
}
