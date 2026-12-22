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
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	// Each mounted cache has a volume and a folder of its own, numbered from 0.
	kernelCacheSourceVolumeName = "kernel-cache-source"
	kernelCacheSourceMountPath  = "/var/run/gkm/kernel-cache"
	kernelCacheTargetVolumeName = "kernel-cache-runtime"
)

// injectKernelCacheArtifact mounts the best cache of each GPU model, or CPU model of nodes without
// an NVIDIA GPU, that the Pod can land on, and returns what they are for. The scheduler has not
// picked a node yet, so the linker chooses between them once the Pod is on one.
func (m *PodMutator) injectKernelCacheArtifact(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
	gpus podGPUs,
) ([]gpumodel.Target, error) {
	selections, err := m.findKernelCacheSelectionsWithConfig(ctx, pod, cfg, gpus)
	if err != nil {
		return nil, err
	}
	var models []gpumodel.Target
	var problem error
	mutatedPod := pod.DeepCopy()
	for _, selection := range selections {
		cache := selection.cache
		if m.RegistryProbe != nil {
			if err := m.RegistryProbe.Check(ctx, m.reader(), pod.Namespace, cfg.Registry, cache.Spec.Artifact.ImageReference); err != nil {
				problem = errors.Join(problem, fmt.Errorf("KernelCache %s/%s: %w", cache.Namespace, cache.Name, err))
				continue
			}
		}
		// A cache that cannot be mounted next to the others must not leave half of its volumes.
		withCache := mutatedPod.DeepCopy()
		if err := injectKernelCacheMount(withCache, cache, cfg); err != nil {
			problem = errors.Join(problem, err)
			continue
		}
		mutatedPod = withCache
		models = append(models, targetOf(cache))
	}
	if len(models) == 0 {
		return nil, problem
	}
	if problem != nil {
		logger.Info("Some matching KernelCaches are not mounted", "pod", pod.GenerateName, "namespace", pod.Namespace, "reason", problem.Error())
	}
	*pod = *mutatedPod
	return models, nil
}

func (m *PodMutator) findKernelCacheSelectionsWithConfig(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
	gpus podGPUs,
) ([]kernelCacheSelection, error) {
	reader := m.reader()
	workload, err := workloadRefForPod(pod)
	if err != nil {
		return nil, err
	}
	modelURI, known, err := resolveWorkloadModelSource(ctx, reader, pod, workload)
	if err != nil {
		return nil, err
	}
	if !known {
		return nil, nil
	}
	requested, err := identityForPod(pod, modelURI, cfg.CacheFolders())
	if err != nil {
		return nil, err
	}
	if requested.Footprints.WorkloadFootprint == "" && requested.Footprints.CompatibilityFootprint == "" {
		return nil, nil
	}
	nodes := &v1alpha1.KernelCacheNodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return nil, err
	}
	candidates := readyKernelCacheCandidates(nodes, pod.Namespace)
	if len(candidates) == 0 {
		return nil, nil
	}

	selections, err := selectKernelCacheCandidates(ctx, reader, pod, requested, candidates, cfg, gpus)
	if err != nil {
		return nil, err
	}
	for _, selection := range selections {
		target := targetOf(selection.cache)
		logger.Info("Matched KernelCache", "kernelCache", client.ObjectKeyFromObject(selection.cache), "matchType", selection.matchType, "gpuModel", target.GPUModel, "cpuModel", target.CPUModel)
	}
	return selections, nil
}

// selectKernelCacheCandidates returns one cache for each GPU or CPU model, and prefers workload matches
// to compatibility matches. When caches fit the Pod but none can be mounted into it, it returns
// why, so that the Pod's creator learns it instead of the Pod starting without a cache in silence.
func selectKernelCacheCandidates(
	ctx context.Context,
	reader client.Reader,
	pod *corev1.Pod,
	requested v1alpha1.KernelCacheIdentity,
	candidates []kernelCacheNodeCandidate,
	cfg *kernelcacheconfig.KernelCacheConfig,
	gpus podGPUs,
) ([]kernelCacheSelection, error) {
	var selections []kernelCacheSelection
	selected := map[gpumodel.Target]bool{}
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
			if err != nil {
				return nil, err
			}
			if !found || selected[targetOf(cache)] || !gpus.canGet(targetOf(cache)) {
				continue
			}
			if err := cacheMountProblem(cache, pod, cfg); err != nil {
				if mountProblem == nil {
					mountProblem = err
				}
				continue
			}
			selected[targetOf(cache)] = true
			selections = append(selections, kernelCacheSelection{cache: cache, matchType: match.matchType})
		}
	}
	if len(selections) == 0 {
		return nil, mountProblem
	}
	return selections, nil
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
		containerPath, err := resolveConsumerCachePath(&pod.Spec, &pod.Spec.Containers[containerIndex], cachePath)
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

	sourceVolume, sourceMount, err := kernelCacheSource(pod, kernelCache, mountType)
	if err != nil {
		return err
	}
	if err := addKernelCacheVolume(&pod.Spec, sourceVolume); err != nil {
		return err
	}
	linker := ensureLinker(pod, &pod.Spec.Containers[containerIndexes[resolvedCachePaths[0].ContainerName]], cfg)
	if err := addKernelCacheVolumeMount(linker, sourceMount, true); err != nil {
		return err
	}

	for index, cachePath := range resolvedCachePaths {
		container := &pod.Spec.Containers[containerIndexes[cachePath.ContainerName]]
		if err := homeCacheOf(&pod.Spec, container).prepareParent(linker, cachePath.ContainerPath); err != nil {
			return err
		}
		targetMount, err := ensureKernelCacheTargetMount(&pod.Spec, container, cachePath)
		if err != nil {
			return err
		}
		if index == 0 {
			// The controller checks, once the runtime is ready, that it compiled nothing that
			// the cache lacks. Only the first cache path holds what vLLM compiles.
			if err := captureconfig.AddCheckCache(linker, captureconfig.CheckCache{
				KernelCache:   kernelCacheUsageRef(kernelCache),
				Volume:        sourceVolume.Name,
				Path:          path.Clean(cachePath.OCIPath),
				ContainerName: cachePath.ContainerName,
				CacheVolume:   captureconfig.Volume{Name: targetMount.Name, SubPath: targetMount.SubPath},
			}); err != nil {
				return err
			}
		}
		kernelcacheutil.PinCacheEnvironment(container, cfg.CacheFolders(), cachePath.OCIPath, cachePath.ContainerPath)
		if err := addKernelCacheVolumeMount(linker, targetMount, false); err != nil {
			return err
		}
		target := gpumodel.TargetOf(kernelCache.Spec.Artifact.GPUModel, kernelCache.Spec.Artifact.CPUModel)
		linker.Args = append(linker.Args,
			target.GPUModel,
			target.CPUModel,
			kernelCacheUsageRef(kernelCache),
			path.Join(sourceMount.MountPath, path.Clean(cachePath.OCIPath)),
			cachePath.ContainerPath,
		)
		if err := addKernelCacheVolumeMount(container, sourceMount, true); err != nil {
			return err
		}
	}
	recordKernelCacheUsage(pod, kernelCache)
	return nil
}

// targetOf returns what a cache was made for.
func targetOf(kernelCache *v1alpha1.KernelCache) gpumodel.Target {
	return gpumodel.TargetOf(kernelCache.Spec.Artifact.GPUModel, kernelCache.Spec.Artifact.CPUModel)
}

func kernelCacheUsageRef(kernelCache *v1alpha1.KernelCache) string {
	return kernelCache.Namespace + "/" + kernelCache.Name
}

// recordKernelCacheUsage lists the caches that the Pod can load. The linker's decision tells
// which one it did.
func recordKernelCacheUsage(pod *corev1.Pod, kernelCache *v1alpha1.KernelCache) {
	refs := constants.KernelCacheUsageRefs(pod.Annotations)
	if ref := kernelCacheUsageRef(kernelCache); !slices.Contains(refs, ref) {
		refs = append(refs, ref)
	}
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	pod.Annotations[constants.KernelCacheUsageAnnotationKey] = strings.Join(refs, ",")
}

func kernelCacheSource(pod *corev1.Pod, kernelCache *v1alpha1.KernelCache, mountType v1alpha1.KernelCacheMountType) (corev1.Volume, corev1.VolumeMount, error) {
	if mountType != v1alpha1.KernelCacheMountTypeOCI {
		return corev1.Volume{}, corev1.VolumeMount{}, fmt.Errorf("unsupported KernelCache mount type %q", mountType)
	}
	index := nextVolumeIndex(&pod.Spec, kernelCacheSourceVolumeName)
	volume := corev1.Volume{
		Name: fmt.Sprintf("%s-%d", kernelCacheSourceVolumeName, index),
		VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{
			Reference:  kernelCache.Spec.Artifact.ImageReference,
			PullPolicy: corev1.PullIfNotPresent,
		}},
	}
	mount := corev1.VolumeMount{
		Name:      volume.Name,
		MountPath: path.Join(kernelCacheSourceMountPath, strconv.Itoa(index)),
		ReadOnly:  true,
	}
	return volume, mount, nil
}

// nextVolumeIndex returns the first number that no volume with the prefix has.
func nextVolumeIndex(podSpec *corev1.PodSpec, prefix string) int {
	index := 0
	for slices.ContainsFunc(podSpec.Volumes, func(volume corev1.Volume) bool { return volume.Name == fmt.Sprintf("%s-%d", prefix, index) }) {
		index++
	}
	return index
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
	cachePath v1alpha1.KernelCachePath,
) (corev1.VolumeMount, error) {
	home := homeCacheOf(podSpec, container)
	for _, existing := range container.VolumeMounts {
		if path.Clean(existing.MountPath) == path.Clean(cachePath.ContainerPath) {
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
		if !home.holds(existing, cachePath.ContainerPath) && volumeMountPathsOverlap(cachePath.ContainerPath, existing.MountPath) {
			return corev1.VolumeMount{}, fmt.Errorf("cache path %q overlaps mount %q", cachePath.ContainerPath, existing.MountPath)
		}
	}

	volume := corev1.Volume{
		Name: fmt.Sprintf("%s-%d", kernelCacheTargetVolumeName, nextVolumeIndex(podSpec, kernelCacheTargetVolumeName)),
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
