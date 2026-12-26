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
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
)

const (
	// Each mounted cache has a volume and a folder of its own, numbered from 0.
	kernelCacheSourceVolumeName = "kernel-cache-source"
	kernelCacheSourceMountPath  = "/var/run/gkm/kernel-cache"
	kernelCacheTargetVolumeName = "kernel-cache-runtime"

	// imageAnswerMaxAge is how long the webhook goes by what a registry said about an image.
	imageAnswerMaxAge = 10 * time.Second
)

// cachesOfPod is what the webhook found among the kernel caches that fit a Pod. The targets are what
// the caches were made for.
type cachesOfPod struct {
	// mounted are the targets of the caches that the Pod can load.
	mounted []gpumodel.Target
	// waiting are the targets of the caches that the Pod goes without for now. No Pod captures them
	// again.
	waiting []gpumodel.Target
	// problems say why the Pod goes without a cache that fits it.
	problems []string
}

// injectKernelCacheArtifact mounts the best cache of each GPU model, or CPU model of nodes without
// an NVIDIA GPU, that the Pod can land on, and returns what they are for. The scheduler has not
// picked a node yet, so the linker chooses between them once the Pod is on one. The kubelet pulls
// all of them before the Pod starts, whichever node it is on, so one that cannot be pulled would
// keep the Pod from starting everywhere: it is left out.
func (m *PodMutator) injectKernelCacheArtifact(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
	gpus podGPUs,
) (cachesOfPod, error) {
	fitting, err := m.findKernelCaches(ctx, pod, cfg, gpus)
	if err != nil {
		return cachesOfPod{}, err
	}
	m.checkImages(ctx, pod.Namespace, cfg, fitting)

	caches := cachesOfPod{}
	mutatedPod := pod.DeepCopy()
	for _, candidate := range fitting {
		target := targetOf(candidate.cache)
		if candidate.problem != nil || slices.Contains(caches.mounted, target) {
			continue
		}
		// A cache that cannot be mounted next to the others must not leave half of its volumes.
		withCache := mutatedPod.DeepCopy()
		if err := injectKernelCacheMount(withCache, candidate.cache, cfg); err != nil {
			candidate.problem = fmt.Errorf("it cannot be mounted into the Pod: %w", err)
			continue
		}
		mutatedPod = withCache
		caches.mounted = append(caches.mounted, target)
		logger.Info("Matched KernelCache", "kernelCache", client.ObjectKeyFromObject(candidate.cache), "matchType", candidate.matchType, "gpuModel", target.GPUModel, "cpuModel", target.CPUModel)
	}
	for _, candidate := range fitting {
		target := targetOf(candidate.cache)
		if candidate.problem == nil || slices.Contains(caches.mounted, target) {
			continue
		}
		if !candidate.captureAgain && !slices.Contains(caches.waiting, target) {
			caches.waiting = append(caches.waiting, target)
		}
		if candidate.lostImage {
			candidate.problem = fmt.Errorf("%w; %s", candidate.problem, lostImageAdvice(candidate, fitting))
		}
		logger.Info("KernelCache is not mounted", "kernelCache", client.ObjectKeyFromObject(candidate.cache), "pod", pod.GenerateName, "namespace", pod.Namespace, "reason", candidate.problem.Error())
		caches.problems = append(caches.problems, fmt.Sprintf("KernelCache %s fits the Pod, but %v", client.ObjectKeyFromObject(candidate.cache), candidate.problem))
	}
	*pod = *mutatedPod
	return caches, nil
}

// checkImages finds the caches whose image the kubelet cannot get. It asks for all images at once: a
// registry that does not answer must not use up the time that the API server gives the webhook.
func (m *PodMutator) checkImages(ctx context.Context, namespace string, cfg *kernelcacheconfig.KernelCacheConfig, fitting []*kernelCacheCandidate) {
	if m.RegistryProbe == nil {
		return
	}
	var group sync.WaitGroup
	for _, candidate := range fitting {
		if candidate.problem != nil {
			continue
		}
		group.Go(func() {
			err := m.RegistryProbe.Check(ctx, imageAnswerMaxAge, m.reader(), namespace, cfg.Registry, candidate.cache.Spec.Artifact.ImageReference)
			if errors.Is(err, registry.ErrImageNotFound) {
				candidate.captureAgain, candidate.lostImage = true, true
				m.reportLostImage(candidate.cache)
			}
			candidate.problem = err
		})
	}
	group.Wait()
}

// reportLostImage lets the controller update the state of a cache whose image is gone. The controller
// asks the registry itself only once in a while. It never waits: the controller may be busy, or run in
// another replica.
func (m *PodMutator) reportLostImage(cache *v1alpha1.KernelCache) {
	select {
	case m.LostImages <- event.GenericEvent{Object: cache.DeepCopy()}:
	default:
	}
}

// lostImageAdvice says which cache to delete, and what comes after it: during a rollout the next Pods can
// start before a node has the cache that the first one captured.
func lostImageAdvice(lost *kernelCacheCandidate, fitting []*kernelCacheCandidate) string {
	advice := fmt.Sprintf("delete KernelCache %s", client.ObjectKeyFromObject(lost.cache))
	for _, other := range fitting {
		if !other.captureAgain && targetOf(other.cache) == targetOf(lost.cache) {
			return fmt.Sprintf("%s, which KernelCache %s replaces once Pods can load it", advice, client.ObjectKeyFromObject(other.cache))
		}
	}
	return advice + ". Pods start without a kernel cache until a Pod has captured a new one and a node has it"
}

// findKernelCaches returns the KernelCaches that fit a Pod and the nodes that it can land on, those
// of its own workload first, with the problem of each that would keep the Pod from starting.
func (m *PodMutator) findKernelCaches(
	ctx context.Context,
	pod *corev1.Pod,
	cfg *kernelcacheconfig.KernelCacheConfig,
	gpus podGPUs,
) ([]*kernelCacheCandidate, error) {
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
	kernelCaches := &v1alpha1.KernelCacheList{}
	if err := reader.List(ctx, kernelCaches, client.InNamespace(pod.Namespace)); err != nil {
		return nil, err
	}
	fitting := fittingKernelCaches(kernelCaches.Items, requested, gpus)
	if len(fitting) == 0 {
		return nil, nil
	}
	nodes := &v1alpha1.KernelCacheNodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return nil, err
	}
	for _, candidate := range fitting {
		candidate.problem = verificationProblem(candidate.cache, cfg)
		if candidate.problem != nil {
			candidate.captureAgain = verificationFailed(candidate.cache)
			candidate.lostImage = imageLost(candidate.cache)
			continue
		}
		if candidate.problem = nodeProblem(candidate.cache, nodes.Items, gpus.nodes, time.Now()); candidate.problem != nil {
			continue
		}
		// Each cache is tried on its own first: the owner of the Pod learns what is in its way.
		if err := injectKernelCacheMount(pod.DeepCopy(), candidate.cache, cfg); err != nil {
			candidate.problem = fmt.Errorf("it cannot be mounted into the Pod: %w", err)
		}
	}
	return fitting, nil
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
