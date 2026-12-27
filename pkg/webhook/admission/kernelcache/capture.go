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
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/podconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	workloads "github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// prepareCapture readies a Pod that can land on a GPU or CPU model which has no kernel cache yet. Its
// cache path becomes a volume that a capture container can read, and the linker carries the
// capture plan. The controller adds the capture container once the runtime is ready, so the Pod
// gets no container that could hold up its start. cached are what the caches are for that the Pod
// has, or that fit it and that it goes without for now, such as one that no node has yet: they are
// not captured again. On a node whose cache the linker loads, nothing is captured. admitted is
// the Pod as it was admitted, before this webhook changed it, which the capture's identity comes
// from: the environment that the webhook adds for the caches it mounts must not count, since the
// Pods that look for the cache do not have it yet. nil means pod.
func (m *PodMutator) prepareCapture(ctx context.Context, pod *corev1.Pod, cfg *kernelcacheconfig.KernelCacheConfig, gpus podGPUs, cached []gpumodel.Target, admitted *corev1.Pod) error {
	if _, prepared, err := captureconfig.PlanOf(pod); prepared || err != nil {
		return err
	}
	workload, err := workloadRefForPod(pod)
	if err != nil {
		return err
	}
	captureID := workloads.RecordedCaptureID(pod)
	if captureID == "" || constants.KernelCacheCaptureRevisionName(workload.Name, captureID, "") == "" {
		return nil
	}
	updatedConfig := cfg.DeepCopy()
	reader := m.reader()
	modelURI, known, err := resolveWorkloadModelSource(ctx, reader, pod, workload)
	if err != nil {
		return err
	}
	if !known {
		return nil
	}
	capture, needed, finished, err := captureNeeded(ctx, reader, pod.Namespace, workload, captureID, gpus, cached)
	if err != nil {
		return err
	}
	if !needed && len(finished) == 0 {
		return nil
	}
	if capture == nil && len(finished) > 0 {
		capture = finished[0]
	}
	if capture != nil {
		// The spec of a capture that the controller made has the paths of the first Pod that
		// captured. An earlier release may have admitted that Pod, and resolved them otherwise.
		if len(capture.Spec.CachePaths) > 0 && capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
			updatedConfig.CachePaths = append([]v1alpha1.KernelCachePath(nil), capture.Spec.CachePaths...)
		}
		if capture.Spec.TargetImage != "" && gpumodel.TargetOf(capture.Spec.GPUModel, capture.Spec.CPUModel).Name() == "" {
			updatedConfig.TargetImage = capture.Spec.TargetImage
		}
	}
	for index := range updatedConfig.CachePaths {
		containerName, err := resolveRuntimeContainerName(pod, updatedConfig.CachePaths[index].ContainerName)
		if err != nil {
			return err
		}
		updatedConfig.CachePaths[index].ContainerName = containerName
		containerIndex := findContainerIndex(pod.Spec.Containers, containerName)
		containerPath, err := resolveCachePath(&pod.Spec, &pod.Spec.Containers[containerIndex], updatedConfig.CachePaths[index])
		if err != nil {
			return err
		}
		updatedConfig.CachePaths[index].ContainerPath = containerPath
		ociPath, err := kernelcacheutil.ResolveOCIPath(updatedConfig.CachePaths[index].OCIPath)
		if err != nil {
			return err
		}
		updatedConfig.CachePaths[index].OCIPath = ociPath
	}
	var containerName string
	if len(updatedConfig.CachePaths) > 0 {
		containerName = updatedConfig.CachePaths[0].ContainerName
	} else if containerName, err = resolveRuntimeContainerName(pod, ""); err != nil {
		return err
	}
	containerIndex := findContainerIndex(pod.Spec.Containers, containerName)
	if containerIndex < 0 {
		return nil
	}
	container := &pod.Spec.Containers[containerIndex]
	if !cacheidentity.IsVersionedRuntimeImage(container.Image) {
		return fmt.Errorf("image %q names no version or digest, so no Pod could tell that a cache fits it; use a version tag or a digest", container.Image)
	}
	// The workers of a group serve nothing and have no probe: they capture once their leader is
	// ready, which the webhook checked.
	leader := workload.Group == nil || workload.Group.WorkerIndex == 0
	if leader && container.ReadinessProbe == nil && container.StartupProbe == nil {
		return fmt.Errorf("container %q needs a readinessProbe: the capture starts once the runtime is ready, after it compiled its kernels", container.Name)
	}
	if len(updatedConfig.CachePaths) == 0 {
		if updatedConfig.CachePaths, err = defaultCachePaths(&pod.Spec, container); err != nil {
			return err
		}
	}
	if updatedConfig.TargetImage == "" {
		if updatedConfig.Registry.Endpoint == "" {
			return errors.New("kernelcache.registry.endpoint is required when no KernelCacheCapture target is configured")
		}
		updatedConfig.TargetImage = constants.KernelCacheTargetImage(updatedConfig.Registry.Endpoint, pod.Namespace, workload.Name, captureID)
	}
	identityPod, identityContainer := pod, container
	if admitted != nil {
		identityPod = admitted
		index := findContainerIndex(identityPod.Spec.Containers, container.Name)
		if index < 0 {
			return fmt.Errorf("container %q was not in the Pod as admitted", container.Name)
		}
		identityContainer = &identityPod.Spec.Containers[index]
	}
	plan := captureconfig.Plan{
		Version:     captureconfig.PlanVersion,
		TargetImage: updatedConfig.TargetImage,
		CachePaths:  updatedConfig.CachePaths,
		RuntimeInfo: runtimeInfoConfig(identityPod, identityContainer, modelURI, cfg.CacheFolders()),
	}
	if workload.Group != nil {
		plan.RuntimeInfo.LeaderRuntimeHash = workload.Group.LeaderRuntimeHash
	}
	if !needed && !outdatedCaptures(finished, plan.RuntimeInfo, pod.Namespace, workload, container) {
		// The caches of the models that the Pod loads none of fit it. They are not ready yet. Or
		// there will be none, which the owner of the Pod learns from this error.
		return failedCaptures(finished)
	}
	if updatedConfig.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret {
		// The capture could not push, and the owner of the Pod learns it from this error.
		if _, err := registryauth.PodLogin(ctx, reader, pod, updatedConfig.Registry); err != nil {
			return err
		}
	}
	mutatedPod := pod.DeepCopy()
	linker := ensureLinker(mutatedPod, &mutatedPod.Spec.Containers[containerIndex], cfg)
	for _, cachePath := range updatedConfig.CachePaths {
		if index := findContainerIndex(pod.Spec.Containers, cachePath.ContainerName); index >= 0 {
			if err := homeCacheOf(&pod.Spec, &pod.Spec.Containers[index]).prepareParent(linker, cachePath.ContainerPath); err != nil {
				return err
			}
		}
		volume, err := ensureCaptureMount(&mutatedPod.Spec, cachePath, cfg.CacheFolders())
		if err != nil {
			return err
		}
		plan.Volumes = append(plan.Volumes, volume)
	}
	// The capture container that the controller adds mounts the registry access, which the
	// controller writes to a Secret owned by the Pod, and which the kubelet keeps up to date.
	secretName := ""
	if updatedConfig.Registry.Auth.GivesAccess() {
		secretName = registryauth.AccessNamePrefix + string(uuid.NewUUID())
	}
	if err := podconfig.ApplyCaptureRegistry(&mutatedPod.Spec, &corev1.Container{}, updatedConfig.Registry, secretName); err != nil {
		return err
	}
	if secretName != "" {
		if mutatedPod.Annotations == nil {
			mutatedPod.Annotations = map[string]string{}
		}
		mutatedPod.Annotations[registryauth.AccessSecretAnnotation] = secretName
	}
	value, err := captureconfig.MarshalPlan(plan)
	if err != nil {
		return err
	}
	linker.Env = append(linker.Env, corev1.EnvVar{Name: captureconfig.PlanEnv, Value: value})
	*pod = *mutatedPod
	return nil
}

// captureFinished reports whether a capture needs no other Pod: it is complete, or failed for a
// reason that another Pod would hit as well. After an Unchanged capture the next Pod tries again.
func captureFinished(capture *v1alpha1.KernelCacheCapture) bool {
	if capture == nil {
		return false
	}
	switch capture.Status.Phase {
	case v1alpha1.KernelCacheCapturePhaseComplete:
		return true
	case v1alpha1.KernelCacheCapturePhaseUnchanged:
		return capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true"
	case v1alpha1.KernelCacheCapturePhaseFailed:
		if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
			return true
		}
		if capture.Status.Artifact != nil || capture.Status.KernelCacheRef != nil {
			return true
		}
		condition := meta.FindStatusCondition(capture.Status.Conditions, kernelcacheutil.KernelCacheCaptureReadyConditionType)
		return condition == nil || condition.Status != metav1.ConditionFalse || !kernelcacheutil.CaptureCanRetry(condition.Reason)
	default:
		return false
	}
}

// captureNeeded reports whether the Pod can land on a GPU or CPU model that has neither a cache nor
// a finished capture, or whose capture or its KernelCache was deleted or is being deleted, and returns
// that model's capture if it exists already. finished are the other captures of the models that the
// Pod loads no cache for, which are complete or failed for good. Their caches may not fit the Pod,
// such as after an upgrade that counts more of a runtime's settings: the Pod captures them again
// when their identity is not the one that its plan captures.
func captureNeeded(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	workload workloadRef,
	captureID string,
	gpus podGPUs,
	cached []gpumodel.Target,
) (*v1alpha1.KernelCacheCapture, bool, []*v1alpha1.KernelCacheCapture, error) {
	models := gpus.models
	if len(models) == 0 {
		// None of the nodes is known. A Pod that has a cache most likely lands where it fits.
		if len(cached) > 0 {
			return nil, false, nil, nil
		}
		if gpus.request.NVIDIA {
			return nil, true, nil, nil
		}
		models = []gpumodel.Target{{}}
	}
	var finished []*v1alpha1.KernelCacheCapture
	for _, model := range models {
		if slices.Contains(cached, model) {
			continue
		}
		capture := &v1alpha1.KernelCacheCapture{}
		name := constants.KernelCacheCaptureRevisionName(workload.Name, captureID, model.Name())
		if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, capture); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, true, nil, nil
			}
			return nil, false, nil, err
		}
		if !capture.DeletionTimestamp.IsZero() {
			// It goes with an earlier workload of the same name once its image is deleted. The
			// controller then makes another one for the Pod.
			return nil, true, nil, nil
		}
		if !captureFinished(capture) {
			return capture, true, nil, nil
		}
		if finalFailure(capture) != nil {
			finished = append(finished, capture)
			continue
		}
		if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" ||
			capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseComplete || capture.Status.Artifact == nil {
			continue
		}
		gone, err := kernelCacheGone(ctx, reader, capture.Status.KernelCacheRef)
		if err != nil {
			return nil, false, nil, err
		}
		if gone {
			return capture, true, nil, nil
		}
		finished = append(finished, capture)
	}
	return nil, false, finished, nil
}

// kernelCacheGone reports whether the KernelCache that a capture made was deleted or is being
// deleted. The controller captures again once it is gone.
func kernelCacheGone(ctx context.Context, reader client.Reader, ref *v1alpha1.NamespacedName) (bool, error) {
	if ref == nil {
		return false, nil
	}
	kernelCache := &v1alpha1.KernelCache{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, kernelCache); err != nil {
		return apierrors.IsNotFound(err), client.IgnoreNotFound(err)
	}
	return kernelCache.DeletionTimestamp != nil, nil
}

// outdatedCaptures reports whether the cache of one of the finished captures does not fit the Pod:
// its identity is not the one that the Pod's plan captures. The controller checks the same before
// it lets the Pod capture again.
func outdatedCaptures(captures []*v1alpha1.KernelCacheCapture, info captureconfig.RuntimeInfo, namespace string, workload workloadRef, container *corev1.Container) bool {
	var group *v1alpha1.KernelCacheCaptureGroup
	if workload.Group != nil {
		group = &v1alpha1.KernelCacheCaptureGroup{Size: workload.Group.Size, WorkerIndex: workload.Group.WorkerIndex}
	}
	identity, err := info.Identity(namespace, workload.Kind, workload.Name, container, group)
	if err != nil {
		return false
	}
	for _, capture := range captures {
		if capture.Status.Artifact != nil && capture.Status.Artifact.Identity.Footprints != identity.Footprints {
			return true
		}
	}
	return false
}

// finalFailure returns why a capture that the controller made failed without an image, when another
// Pod would fail for the same reason, or nil.
func finalFailure(capture *v1alpha1.KernelCacheCapture) *metav1.Condition {
	if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" ||
		capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed ||
		capture.Status.Artifact != nil || capture.Status.KernelCacheRef != nil {
		return nil
	}
	condition := meta.FindStatusCondition(capture.Status.Conditions, kernelcacheutil.KernelCacheCaptureReadyConditionType)
	if condition == nil || condition.Status != metav1.ConditionFalse || kernelcacheutil.CaptureCanRetry(condition.Reason) {
		return nil
	}
	return condition
}

// failedCaptures returns an error that says which of the captures failed for good, and why. The
// Pods of the revision compile their kernels at each start until somebody acts on it.
func failedCaptures(captures []*v1alpha1.KernelCacheCapture) error {
	var failures []error
	for _, capture := range captures {
		if failure := finalFailure(capture); failure != nil {
			failures = append(failures, fmt.Errorf("KernelCacheCapture %s failed (%s: %s), and no other Pod captures until it is deleted", capture.Name, failure.Reason, strings.TrimSuffix(failure.Message, ".")))
		}
	}
	return errors.Join(failures...)
}

func runtimeInfoConfig(pod *corev1.Pod, container *corev1.Container, modelURI string, caches []kernelcacheutil.CacheFolder) captureconfig.RuntimeInfo {
	runtime := buildRuntimeIdentityFactors(pod, container, modelURI, caches)
	return captureconfig.RuntimeInfo{
		RuntimeImage:    runtime.RuntimeImage,
		CommandHash:     runtime.CommandHash,
		ArgsHash:        runtime.ArgsHash,
		ModelURIHash:    runtime.ModelURIHash,
		RuntimeArgsHash: runtime.RuntimeArgsHash,
		RuntimeEnvHash:  runtime.RuntimeEnvHash,
	}
}

// defaultCachePaths returns the default cache path for the runtime container.
// Triton cache discovery is not inferred; it must be configured explicitly.
func defaultCachePaths(podSpec *corev1.PodSpec, container *corev1.Container) ([]v1alpha1.KernelCachePath, error) {
	containerPath, err := resolveCachePath(podSpec, container, v1alpha1.KernelCachePath{})
	if err != nil {
		return nil, err
	}
	ociPath, err := kernelcacheutil.ResolveOCIPath("")
	if err != nil {
		return nil, err
	}
	return []v1alpha1.KernelCachePath{{
		ContainerName: container.Name,
		ContainerPath: containerPath,
		OCIPath:       ociPath,
	}}, nil
}

// ensureCaptureMount makes the cache path a writable volume of the runtime container, an emptyDir
// unless the runtime mounts one there itself, and returns that volume and its folder.
func ensureCaptureMount(podSpec *corev1.PodSpec, cachePath v1alpha1.KernelCachePath, caches []kernelcacheutil.CacheFolder) (captureconfig.Volume, error) {
	if err := validateCachePath(cachePath); err != nil {
		return captureconfig.Volume{}, err
	}
	containerIndex := findContainerIndex(podSpec.Containers, cachePath.ContainerName)
	if containerIndex < 0 {
		return captureconfig.Volume{}, fmt.Errorf("cache container %q was not found", cachePath.ContainerName)
	}
	container := &podSpec.Containers[containerIndex]
	home := homeCacheOf(podSpec, container)
	kernelcacheutil.PinCacheEnvironment(container, caches, cachePath.OCIPath, cachePath.ContainerPath)
	for _, existing := range container.VolumeMounts {
		// A second volume at the same folder, spelled in another way, would hide what the runtime
		// writes from the capture.
		if path.Clean(existing.MountPath) == path.Clean(cachePath.ContainerPath) {
			if existing.ReadOnly {
				return captureconfig.Volume{}, fmt.Errorf("capture path %q is read-only", existing.MountPath)
			}
			if existing.SubPathExpr != "" {
				return captureconfig.Volume{}, fmt.Errorf("capture path %q mounts a folder of its volume by subPathExpr, which the capture container cannot follow; use subPath", existing.MountPath)
			}
			return captureconfig.Volume{Name: existing.Name, SubPath: existing.SubPath}, nil
		}
		if !home.holds(existing, cachePath.ContainerPath) && strings.HasPrefix(cachePath.ContainerPath, strings.TrimSuffix(existing.MountPath, "/")+"/") {
			return captureconfig.Volume{}, fmt.Errorf("capture path %q overlaps mount %q; configure an exact cache mount", cachePath.ContainerPath, existing.MountPath)
		}
	}
	volume := corev1.Volume{
		Name:         fmt.Sprintf("%s-%d", kernelCacheTargetVolumeName, nextVolumeIndex(podSpec, kernelCacheTargetVolumeName)),
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	podSpec.Volumes = append(podSpec.Volumes, volume)
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{Name: volume.Name, MountPath: cachePath.ContainerPath})
	return captureconfig.Volume{Name: volume.Name}, nil
}

func validateCachePath(cachePath v1alpha1.KernelCachePath) error {
	if !path.IsAbs(cachePath.ContainerPath) || path.Clean(cachePath.ContainerPath) == "/" || strings.ContainsAny(cachePath.ContainerPath, "$\x00") {
		return fmt.Errorf("invalid cache containerPath %q", cachePath.ContainerPath)
	}
	cleanOCIPath := path.Clean(cachePath.OCIPath)
	if cachePath.OCIPath == "" || path.IsAbs(cachePath.OCIPath) || cleanOCIPath == "." || cleanOCIPath == ".." || strings.HasPrefix(cleanOCIPath, "../") || strings.ContainsRune(cachePath.OCIPath, '\x00') {
		return fmt.Errorf("invalid cache ociPath %q", cachePath.OCIPath)
	}
	return nil
}

func findContainerIndex(containers []corev1.Container, name string) int {
	return slices.IndexFunc(containers, func(c corev1.Container) bool { return c.Name == name })
}
