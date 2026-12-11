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
	"context"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

const (
	kernelCacheSourceVolumeName = "kernel-cache-source"
	kernelCacheSourceMountPath  = "/var/run/gkm/kernel-cache"
	kernelCacheLinkerName       = "kernel-cache-linker"

	// kernelCacheLinkerCopyLimit is the size up to which the linker copies a file instead of
	// linking it, in the units of find -size.
	kernelCacheLinkerCopyLimit = "-1025k"

	kernelCacheLinkerScript = `set -eu
echo "kernel-cache-linker: starting cache materialization"
while [ "$#" -gt 0 ]; do
    source="$1"
    target="$2"
    shift 2
    echo "kernel-cache-linker: linking $source to $target"
    if [ ! -d "$source" ]; then
        # The Pod starts without this cache rather than not at all.
        echo "kernel-cache-linker: skipped $target: the cache image has no $source" >&2
        continue
    fi
    mkdir -p "$target"
    # -f: after a node reboot the links of the first run are still there.
    cp -srf "$source"/. "$target"/
    # Runtimes open their lock and log files for writing, which a link into the read-only
    # image volume refuses (EROFS). They create them again on demand.
    find "$target" -type l \( -name '*.lock' -o -name '*.log' \) -exec rm -f {} +
    # Runtimes also rewrite some small files in place, such as vLLM's index of its compiled
    # graphs. They get copies of the small files; the large ones stay linked.
    (cd "$source" && find . -type f ! -name '*.lock' ! -name '*.log' -size ` + kernelCacheLinkerCopyLimit + ` \
        -exec cp --remove-destination --parents -t "$target" {} +)
    # The runtime can run as another user than the linker: it must still add and rewrite
    # files. Files that the runtime wrote before a node reboot are not the linker's to change.
    find "$target" \( -type d -o -type f \) -exec chmod a+rwX {} + 2>/dev/null || true
    echo "kernel-cache-linker: completed $target"
done
echo "kernel-cache-linker: cache materialization completed"`
)

func (m *PodMutator) injectKernelCacheArtifact(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	selection, found, err := m.findKernelCacheSelectionWithConfig(ctx, pod, cfg)
	if err != nil {
		return false, err
	}
	if !found {
		return false, nil
	}
	if m.RegistryProbe != nil {
		if err := m.RegistryProbe.Check(ctx, m.reader(), pod.Namespace, cfg.Registry, selection.cache.Spec.Artifact.ImageReference); err != nil {
			return false, fmt.Errorf("KernelCache %s/%s: %w", selection.cache.Namespace, selection.cache.Name, err)
		}
	}
	mutatedPod := pod.DeepCopy()
	if err := injectKernelCacheMount(mutatedPod, selection.cache, cfg); err != nil {
		return false, err
	}
	runtimeName, err := resolveRuntimeContainerName(mutatedPod, selection.cache.Spec.Artifact.CachePaths[0].ContainerName)
	if err != nil {
		return false, err
	}
	runtime := &mutatedPod.Spec.Containers[findContainerIndex(mutatedPod.Spec.Containers, runtimeName)]
	if user, nonRoot := runtimeUser(mutatedPod, runtime); user == nil && nonRoot && !m.assignsUserIDs(ctx, pod.Namespace) {
		// The linker image runs as root, which a Pod that must run as non-root refuses, and
		// nothing names the runtime's user. The files that the linker makes are writable by
		// all, so any user does.
		if index := findContainerIndex(mutatedPod.Spec.InitContainers, kernelCacheLinkerName); index >= 0 {
			linker := &mutatedPod.Spec.InitContainers[index]
			if linker.SecurityContext == nil {
				linker.SecurityContext = &corev1.SecurityContext{}
			}
			linker.SecurityContext.RunAsUser = ptr.To(kernelCacheLinkerUser)
		}
	}
	*pod = *mutatedPod
	return true, nil
}

func (m *PodMutator) findKernelCacheSelectionWithConfig(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (*kernelCacheSelection, bool, error) {
	reader := m.Reader
	if reader == nil {
		reader = m.Client
	}

	workload, err := workloadRefForPod(pod)
	if err != nil {
		return nil, false, err
	}
	modelURI, known, err := resolveWorkloadModelSource(ctx, reader, pod, workload)
	if err != nil {
		return nil, false, err
	}
	if !known {
		return nil, false, nil
	}
	requested, err := identityForPod(pod, modelURI)
	if err != nil {
		return nil, false, err
	}
	if requested.Footprints.WorkloadFootprint == "" && requested.Footprints.CompatibilityFootprint == "" {
		return nil, false, nil
	}
	nodes := &v1alpha1.KernelCacheNodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return nil, false, err
	}
	candidates := readyKernelCacheCandidates(nodes, pod.Namespace)
	if len(candidates) == 0 {
		return nil, false, nil
	}

	if selection, found, err := selectKernelCacheCandidate(ctx, reader, pod, requested, candidates, cfg); err != nil {
		return nil, false, err
	} else if found {
		logger.Info("Matched KernelCache", "kernelCache", client.ObjectKeyFromObject(selection.cache), "matchType", selection.matchType)
		return selection, true, nil
	}
	return nil, false, nil
}

// selectKernelCacheCandidate prefers workload matches and then compatibility matches. When caches
// fit the Pod but none can be mounted into it, it returns why, so that the Pod's creator learns
// it instead of the Pod starting without a cache in silence.
func selectKernelCacheCandidate(
	ctx context.Context,
	reader client.Reader,
	pod *corev1.Pod,
	requested v1alpha1.KernelCacheIdentity,
	candidates []kernelCacheNodeCandidate,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (*kernelCacheSelection, bool, error) {
	var mountProblem error
	for _, match := range []struct {
		matches   func(v1alpha1.KernelCacheIdentity, kernelCacheNodeCandidate) bool
		matchType kernelCacheMatch
	}{
		{candidateMatchesWorkload, kernelCacheMatchWorkload},
		{candidateMatchesCompatibility, kernelCacheMatchCompatibility},
	} {
		for _, candidate := range candidates {
			if !match.matches(requested, candidate) {
				continue
			}
			cache, found, err := loadKernelCacheCandidate(ctx, reader, pod, candidate, cfg)
			var unmountable *cacheMountError
			if errors.As(err, &unmountable) {
				if mountProblem == nil {
					mountProblem = err
				}
				continue
			}
			if err != nil {
				return nil, false, err
			}
			if found {
				return &kernelCacheSelection{cache: cache, matchType: match.matchType}, true, nil
			}
		}
	}
	return nil, false, mountProblem
}

func loadKernelCacheCandidate(
	ctx context.Context,
	reader client.Reader,
	pod *corev1.Pod,
	candidate kernelCacheNodeCandidate,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (*v1alpha1.KernelCache, bool, error) {
	cache := &v1alpha1.KernelCache{}
	key := client.ObjectKey{Namespace: candidate.ref.Namespace, Name: candidate.ref.Name}
	if err := reader.Get(ctx, key, cache); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	// A KernelCache that is being deleted may lose its image from the registry at any moment.
	if cache.Namespace != pod.Namespace || !cache.DeletionTimestamp.IsZero() ||
		!candidateMatchesKernelCache(candidate, cache) || !kernelCacheVerificationAllowsUse(cache, cfg) {
		return nil, false, nil
	}
	if err := cacheMountProblem(cache, pod, cfg); err != nil {
		return nil, false, err
	}
	return cache, true, nil
}

func injectKernelCacheMount(pod *corev1.Pod, kernelCache *v1alpha1.KernelCache, cfg *kernelcacheconfig.KernelCacheConfig) error {
	if len(kernelCache.Spec.Artifact.CachePaths) == 0 {
		return fmt.Errorf("KernelCache %s/%s has no cache paths", kernelCache.Namespace, kernelCache.Name)
	}
	if kernelCache.Spec.Artifact.ImageReference == "" {
		return fmt.Errorf("KernelCache %s/%s has no artifact image reference", kernelCache.Namespace, kernelCache.Name)
	}

	resolvedCachePaths := make([]v1alpha1.KernelCachePath, len(kernelCache.Spec.Artifact.CachePaths))
	containerIndexes := make(map[string]int, len(kernelCache.Spec.Artifact.CachePaths))
	for index, cachePath := range kernelCache.Spec.Artifact.CachePaths {
		containerName, err := resolveRuntimeContainerName(pod, cachePath.ContainerName)
		if err != nil {
			return err
		}
		cachePath.ContainerName = containerName
		containerIndex := findContainerIndex(pod.Spec.Containers, cachePath.ContainerName)
		if containerIndex < 0 {
			return fmt.Errorf("cache container %q was not found", cachePath.ContainerName)
		}
		ociPath, err := kernelcacheutil.ResolveOCIPath(cachePath.OCIPath)
		if err != nil {
			return err
		}
		cachePath.OCIPath = ociPath
		containerPath, err := kernelcacheutil.ResolveConsumerContainerPath(&pod.Spec.Containers[containerIndex], ociPath, cachePath.ContainerPath)
		if err != nil {
			return err
		}
		cachePath.ContainerPath = containerPath
		resolvedCachePaths[index] = cachePath
		if err := validateCachePath(cachePath); err != nil {
			return err
		}
		containerIndexes[cachePath.ContainerName] = containerIndex
	}

	mountType := kernelCache.Spec.MountType
	if mountType == "" {
		mountType = v1alpha1.KernelCacheMountType(cfg.DefaultMountType)
	}
	if mountType == "" {
		mountType = v1alpha1.KernelCacheMountTypeOCI
	}
	if mountType != v1alpha1.KernelCacheMountTypeOCI {
		return fmt.Errorf("unsupported KernelCache mount type %q", mountType)
	}

	sourceVolume, err := kernelCacheSourceVolume(kernelCache, mountType)
	if err != nil {
		return err
	}
	if err := addKernelCacheVolume(&pod.Spec, sourceVolume); err != nil {
		return err
	}

	linkerArgs := []string{kernelCacheLinkerScript, kernelCacheLinkerName}
	linker := corev1.Container{
		Name:            kernelCacheLinkerName,
		Image:           kernelCacheLinkerImage(cfg),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/bin/sh", "-c"},
		// A namespace with a ResourceQuota refuses Pods with a container that sets none. The
		// linker only creates links.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
	}
	linker.VolumeMounts = append(linker.VolumeMounts, corev1.VolumeMount{
		Name:      kernelCacheSourceVolumeName,
		MountPath: kernelCacheSourceMountPath,
		ReadOnly:  true,
	})

	for index, cachePath := range resolvedCachePaths {
		container := &pod.Spec.Containers[containerIndexes[cachePath.ContainerName]]
		targetMount, err := ensureKernelCacheTargetMount(&pod.Spec, container, index, cachePath)
		if err != nil {
			return err
		}
		kernelcacheutil.PinVLLMCacheRoot(container, cachePath.OCIPath, cachePath.ContainerPath)
		if err := addKernelCacheVolumeMount(&linker, targetMount, false); err != nil {
			return err
		}
		linkerArgs = append(linkerArgs,
			path.Join(kernelCacheSourceMountPath, path.Clean(cachePath.OCIPath)),
			cachePath.ContainerPath,
		)
		if err := addKernelCacheVolumeMount(container, corev1.VolumeMount{
			Name:      kernelCacheSourceVolumeName,
			MountPath: kernelCacheSourceMountPath,
			ReadOnly:  true,
		}, true); err != nil {
			return err
		}
	}
	linker.Args = linkerArgs
	linker.SecurityContext = injectedSecurityContext(&pod.Spec.Containers[containerIndexes[resolvedCachePaths[0].ContainerName]])

	if findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName) < 0 {
		pod.Spec.InitContainers = append([]corev1.Container{linker}, pod.Spec.InitContainers...)
	}
	if err := recordKernelCacheUsage(pod, kernelCache); err != nil {
		return err
	}
	return nil
}

func recordKernelCacheUsage(pod *corev1.Pod, kernelCache *v1alpha1.KernelCache) error {
	usageRef := kernelCache.Namespace + "/" + kernelCache.Name
	if existing := pod.Annotations[constants.KernelCacheUsageAnnotationKey]; existing != "" && existing != usageRef {
		return fmt.Errorf("Pod already records KernelCache %q", existing)
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[constants.KernelCacheUsageAnnotationKey] = usageRef
	return nil
}

func kernelCacheSourceVolume(kernelCache *v1alpha1.KernelCache, mountType v1alpha1.KernelCacheMountType) (corev1.Volume, error) {
	volume := corev1.Volume{Name: kernelCacheSourceVolumeName}
	if mountType == v1alpha1.KernelCacheMountTypeOCI {
		volume.Image = &corev1.ImageVolumeSource{
			Reference:  kernelCache.Spec.Artifact.ImageReference,
			PullPolicy: corev1.PullIfNotPresent,
		}
		return volume, nil
	}
	return corev1.Volume{}, fmt.Errorf("unsupported KernelCache mount type %q", mountType)
}

func kernelCacheLinkerImage(cfg *kernelcacheconfig.KernelCacheConfig) string {
	if cfg.PrefetchImage != "" {
		return cfg.PrefetchImage
	}
	return kernelcacheconfig.DefaultKernelCachePrefetchImage
}

func addKernelCacheVolume(podSpec *corev1.PodSpec, volume corev1.Volume) error {
	index := slices.IndexFunc(podSpec.Volumes, func(existing corev1.Volume) bool { return existing.Name == volume.Name })
	if index < 0 {
		podSpec.Volumes = append(podSpec.Volumes, volume)
		return nil
	}
	if !reflect.DeepEqual(podSpec.Volumes[index], volume) {
		return fmt.Errorf("conflicting volume %q", volume.Name)
	}
	return nil
}

func ensureKernelCacheTargetMount(
	podSpec *corev1.PodSpec,
	container *corev1.Container,
	index int,
	cachePath v1alpha1.KernelCachePath,
) (corev1.VolumeMount, error) {
	for _, existing := range container.VolumeMounts {
		if existing.MountPath == cachePath.ContainerPath {
			if existing.ReadOnly {
				return corev1.VolumeMount{}, fmt.Errorf("cache path %q is read-only", cachePath.ContainerPath)
			}
			// The linker fills the volume with links into the cache image, which exist only in
			// this Pod. On a volume that outlives the Pod, such as a PersistentVolumeClaim, they
			// would replace the files that other Pods find there.
			if index := slices.IndexFunc(podSpec.Volumes, func(volume corev1.Volume) bool { return volume.Name == existing.Name }); index < 0 ||
				podSpec.Volumes[index].EmptyDir == nil {
				return corev1.VolumeMount{}, fmt.Errorf("cache path %q is volume %q, which is not an emptyDir; the kernel cache is mounted only into an emptyDir", cachePath.ContainerPath, existing.Name)
			}
			return existing, nil
		}
		if volumeMountPathsOverlap(cachePath.ContainerPath, existing.MountPath) {
			return corev1.VolumeMount{}, fmt.Errorf("cache path %q overlaps mount %q", cachePath.ContainerPath, existing.MountPath)
		}
	}

	volume := corev1.Volume{
		Name: fmt.Sprintf("kernel-cache-runtime-%d", index),
		VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{},
		},
	}
	if err := addKernelCacheVolume(podSpec, volume); err != nil {
		return corev1.VolumeMount{}, err
	}
	mount := corev1.VolumeMount{Name: volume.Name, MountPath: cachePath.ContainerPath}
	container.VolumeMounts = append(container.VolumeMounts, mount)
	return mount, nil
}

func addKernelCacheVolumeMount(container *corev1.Container, mount corev1.VolumeMount, readOnly bool) error {
	for _, existing := range container.VolumeMounts {
		if existing.MountPath == mount.MountPath {
			if existing.Name != mount.Name || (readOnly && !existing.ReadOnly) {
				return fmt.Errorf("conflicting mount at %q", mount.MountPath)
			}
			return nil
		}
		if volumeMountPathsOverlap(mount.MountPath, existing.MountPath) {
			return fmt.Errorf("mount path %q overlaps mount %q", mount.MountPath, existing.MountPath)
		}
	}
	if readOnly {
		mount.ReadOnly = true
	}
	container.VolumeMounts = append(container.VolumeMounts, mount)
	return nil
}

func volumeMountPathsOverlap(first, second string) bool {
	first = strings.TrimSuffix(path.Clean(first), "/")
	second = strings.TrimSuffix(path.Clean(second), "/")
	return first == second || strings.HasPrefix(first, second+"/") || strings.HasPrefix(second, first+"/")
}
