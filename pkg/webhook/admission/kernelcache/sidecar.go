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
	"net"
	"path"
	"reflect"
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/podconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
)

const (
	sidecarName = kernelcacheutil.MCVContainerName
)

// injectMCVSidecar adds the capture sidecar to a Pod that can land on a GPU model which has no
// kernel cache yet. mounted are the models of the caches that the Pod already has. On a node whose
// cache the linker loads, the sidecar stays idle.
func (m *PodMutator) injectMCVSidecar(ctx context.Context, pod *corev1.Pod, cfg *kernelcacheconfig.KernelCacheConfig, gpus podGPUs, mounted []string) error {
	if findContainerIndex(pod.Spec.Containers, sidecarName) >= 0 {
		return nil
	}
	workload, err := workloadRefForPod(pod)
	if err != nil {
		return err
	}
	revisionID := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	if workload.Kind != constants.KernelCacheWorkloadKind || revisionID == "" {
		return nil
	}
	captureID := string(uuid.NewUUID())
	// The controller replaces the name and the target image by those of the node's GPU model, once
	// the linker has found it.
	captureName := constants.KernelCacheCaptureRevisionName(workload.Name, revisionID, "")
	if captureName == "" {
		return nil
	}
	updatedConfig := cfg.DeepCopy()
	reader := m.Reader
	if reader == nil {
		reader = m.Client
	}
	modelURI, known, err := resolveWorkloadModelSource(ctx, reader, pod, workload)
	if err != nil {
		return err
	}
	if !known {
		return nil
	}
	capture, needed, err := captureForSidecar(ctx, reader, pod.Namespace, workload, revisionID, gpus, mounted)
	if err != nil {
		return err
	}
	if !needed {
		return nil
	}
	if capture != nil {
		if len(capture.Spec.CachePaths) > 0 {
			updatedConfig.CachePaths = append([]v1alpha1.KernelCachePath(nil), capture.Spec.CachePaths...)
		}
		if capture.Spec.TargetImage != "" && capture.Spec.GPUModel == "" {
			updatedConfig.TargetImage = capture.Spec.TargetImage
		}
	}
	if len(updatedConfig.CachePaths) > 0 {
		for index := range updatedConfig.CachePaths {
			containerName, err := resolveRuntimeContainerName(pod, updatedConfig.CachePaths[index].ContainerName)
			if err != nil {
				return err
			}
			updatedConfig.CachePaths[index].ContainerName = containerName
			containerIndex := findContainerIndex(pod.Spec.Containers, containerName)
			containerPath, err := kernelcacheutil.ResolveContainerPath(
				&pod.Spec.Containers[containerIndex],
				updatedConfig.CachePaths[index].ContainerPath,
			)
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
	}
	var containerName string
	if len(updatedConfig.CachePaths) > 0 {
		containerName = updatedConfig.CachePaths[0].ContainerName
	} else {
		containerName, err = resolveRuntimeContainerName(pod, "")
		if err != nil {
			return err
		}
	}
	containerIndex := findContainerIndex(pod.Spec.Containers, containerName)
	if containerIndex < 0 {
		return nil
	}
	container := &pod.Spec.Containers[containerIndex]
	if !cacheidentity.IsVersionedRuntimeImage(container.Image) {
		return fmt.Errorf("image %q names no version or digest, so no Pod could tell that a cache fits it; use a version tag or a digest", container.Image)
	}
	if len(updatedConfig.CachePaths) == 0 {
		updatedConfig.CachePaths, err = defaultCachePaths(container)
		if err != nil {
			return err
		}
	}
	readinessConfig, err := readinessProbeConfig(container, updatedConfig.MCVCaptureReadinessTimeoutSeconds)
	if err != nil {
		return err
	}
	runtimeInfo := runtimeInfoConfig(pod, container, modelURI)
	if updatedConfig.TargetImage == "" {
		if updatedConfig.Registry.Endpoint == "" {
			return errors.New("kernelcache.registry.endpoint is required when no KernelCacheCapture target is configured")
		}
		targetID := revisionID
		updatedConfig.TargetImage = constants.KernelCacheTargetImage(
			updatedConfig.Registry.Endpoint,
			pod.Namespace,
			workload.Name,
			targetID,
		)
	}

	if updatedConfig.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		updatedConfig.CredentialSecretName = "mcv-registry-" + captureID
	}
	updatedConfig.ReporterSecretName = reporter.SecretName(captureID)
	updatedConfig.CaptureName = captureName
	updatedConfig.CaptureNamespace = pod.Namespace
	updatedConfig.CaptureSessionID = captureID
	manifests, err := getSidecarManifestsWithConfigs(updatedConfig, readinessConfig, runtimeInfo)
	if err != nil {
		return err
	}
	mutatedPod := pod.DeepCopy()
	sidecar := &manifests.Containers[0]
	sidecar.SecurityContext = injectedSecurityContext(container)
	if user, nonRoot := runtimeUser(pod, container); user == nil && !nonRoot && !m.assignsUserIDs(ctx, pod.Namespace) {
		// The runtime runs as its image's user, root in the vLLM and SGLang images, and some
		// files it writes are readable by their owner only: torch 2.14 saves vLLM's compiled
		// model 0600, and the CUDA driver makes its cache directory 0700.
		sidecar.SecurityContext.RunAsUser = ptr.To[int64](0)
	}
	for index, cachePath := range updatedConfig.CachePaths {
		if err := addCacheMount(&mutatedPod.Spec, sidecar, index, cachePath, manifests.Volumes[index]); err != nil {
			return err
		}
	}
	for _, volume := range manifests.Volumes[len(updatedConfig.CachePaths):] {
		index := slices.IndexFunc(mutatedPod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == volume.Name })
		if index < 0 {
			mutatedPod.Spec.Volumes = append(mutatedPod.Spec.Volumes, volume)
		} else if !reflect.DeepEqual(mutatedPod.Spec.Volumes[index], volume) {
			return fmt.Errorf("conflicting volume %q", volume.Name)
		}
	}
	if err := shareDecision(mutatedPod, ensureLinker(mutatedPod, container, cfg), sidecar); err != nil {
		return err
	}
	mutatedPod.Spec.Containers = append(mutatedPod.Spec.Containers, *sidecar)
	if mutatedPod.Annotations == nil {
		mutatedPod.Annotations = map[string]string{}
	}
	mutatedPod.Annotations[reporter.AccessSecretAnnotation] = updatedConfig.ReporterSecretName
	if updatedConfig.CredentialSecretName != "" {
		mutatedPod.Annotations[registryauth.AccessSecretAnnotation] = updatedConfig.CredentialSecretName
	}
	*pod = *mutatedPod
	return nil
}

func skipSidecarForTerminalCapture(capture *v1alpha1.KernelCacheCapture) bool {
	if capture == nil {
		return false
	}
	switch capture.Status.Phase {
	case v1alpha1.KernelCacheCapturePhaseComplete,
		v1alpha1.KernelCacheCapturePhaseUnchanged:
		return true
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

// captureForSidecar reports whether the Pod can land on a GPU model that has neither a cache nor a
// finished capture, and returns that model's capture if it exists already.
func captureForSidecar(
	ctx context.Context,
	reader client.Reader,
	namespace string,
	workload workloadRef,
	revisionID string,
	gpus podGPUs,
	mounted []string,
) (*v1alpha1.KernelCacheCapture, bool, error) {
	models := gpus.models
	if len(models) == 0 {
		// None of the nodes is known. A Pod that has a cache most likely lands where it fits.
		if len(mounted) > 0 {
			return nil, false, nil
		}
		if gpus.request.NVIDIA {
			return nil, true, nil
		}
		models = []string{""}
	}
	for _, model := range models {
		if slices.Contains(mounted, model) {
			continue
		}
		capture := &v1alpha1.KernelCacheCapture{}
		name := constants.KernelCacheCaptureRevisionName(workload.Name, revisionID, model)
		if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, capture); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, true, nil
			}
			return nil, false, err
		}
		if !skipSidecarForTerminalCapture(capture) {
			return capture, true, nil
		}
	}
	return nil, false, nil
}

func getSidecarManifestsWithConfigs(cfg *kernelcacheconfig.KernelCacheConfig, readiness captureconfig.ReadinessConfig, runtimeInfo captureconfig.RuntimeInfo) (corev1.PodSpec, error) {
	captureValue, err := captureconfig.MarshalCaptureConfig(captureconfig.CaptureConfig{
		Version:     captureconfig.CurrentVersion,
		CacheDir:    "/workspace/cache/0",
		TargetImage: cfg.TargetImage,
		Capture: captureconfig.CaptureIdentity{
			Name:      cfg.CaptureName,
			Namespace: cfg.CaptureNamespace,
			SessionID: cfg.CaptureSessionID,
		},
		CachePaths: cfg.CachePaths,
	})
	if err != nil {
		return corev1.PodSpec{}, err
	}
	readinessValue, err := captureconfig.MarshalReadinessConfig(readiness)
	if err != nil {
		return corev1.PodSpec{}, err
	}
	runtimeValue, err := captureconfig.MarshalRuntimeInfo(runtimeInfo)
	if err != nil {
		return corev1.PodSpec{}, err
	}
	manifests := corev1.PodSpec{}
	sidecar := corev1.Container{
		Name:            sidecarName,
		Image:           cfg.MCVImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Resources:       cfg.MCVResourceRequirements(),
		Env: []corev1.EnvVar{
			{Name: captureconfig.CaptureModeEnv, Value: "true"},
			{Name: captureconfig.CaptureConfigEnv, Value: captureValue},
			{Name: captureconfig.ReadinessConfigEnv, Value: readinessValue},
			{Name: captureconfig.RuntimeInfoEnv, Value: runtimeValue},
			{Name: "MCV_SOURCE_POD_NAME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}},
		},
	}

	for index := range cfg.CachePaths {
		name := fmt.Sprintf("mcv-cache-%d", index)
		manifests.Volumes = append(manifests.Volumes, corev1.Volume{
			Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
		})
		sidecar.VolumeMounts = append(sidecar.VolumeMounts, corev1.VolumeMount{
			Name: name, MountPath: fmt.Sprintf("/workspace/cache/%d", index),
		})
	}
	if err := podconfig.ApplyCaptureRegistry(&manifests, &sidecar, cfg.Registry, cfg.CredentialSecretName); err != nil {
		return corev1.PodSpec{}, err
	}
	if err := podconfig.ApplyCaptureReporter(&manifests, &sidecar, cfg.ReporterSecretName); err != nil {
		return corev1.PodSpec{}, err
	}
	manifests.Containers = []corev1.Container{sidecar}
	return manifests, nil
}

func runtimeInfoConfig(pod *corev1.Pod, container *corev1.Container, modelURI string) captureconfig.RuntimeInfo {
	runtime := buildRuntimeIdentityFactors(pod, container, modelURI)
	return captureconfig.RuntimeInfo{
		CommandHash:     runtime.CommandHash,
		ArgsHash:        runtime.ArgsHash,
		ModelURIHash:    runtime.ModelURIHash,
		RuntimeArgsHash: runtime.RuntimeArgsHash,
		RuntimeEnvHash:  runtime.RuntimeEnvHash,
	}
}

// defaultCachePaths returns the default cache path for the runtime container.
// Triton cache discovery is not inferred; it must be configured explicitly.
func defaultCachePaths(container *corev1.Container) ([]v1alpha1.KernelCachePath, error) {
	containerPath, err := kernelcacheutil.ResolveContainerPath(container, "")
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

func addCacheMount(podSpec *corev1.PodSpec, sidecar *corev1.Container, index int, cachePath v1alpha1.KernelCachePath, volume corev1.Volume) error {
	if err := validateCachePath(cachePath); err != nil {
		return err
	}
	containerIndex := findContainerIndex(podSpec.Containers, cachePath.ContainerName)
	if containerIndex < 0 {
		return fmt.Errorf("cache container %q was not found", cachePath.ContainerName)
	}

	container := &podSpec.Containers[containerIndex]
	kernelcacheutil.PinVLLMCacheRoot(container, cachePath.OCIPath, cachePath.ContainerPath)
	mount := corev1.VolumeMount{Name: volume.Name, MountPath: cachePath.ContainerPath}
	reusedMount := false

	for _, existing := range container.VolumeMounts {
		if existing.MountPath == mount.MountPath {
			if existing.ReadOnly {
				return fmt.Errorf("capture path %q is read-only", existing.MountPath)
			}
			mount = existing
			reusedMount = true
			break
		}
		if strings.HasPrefix(mount.MountPath, strings.TrimSuffix(existing.MountPath, "/")+"/") {
			return fmt.Errorf("capture path %q overlaps mount %q; configure an exact cache mount", mount.MountPath, existing.MountPath)
		}
	}

	if !reusedMount {
		if slices.ContainsFunc(podSpec.Volumes, func(v corev1.Volume) bool { return v.Name == volume.Name }) {
			return fmt.Errorf("conflicting volume %q", volume.Name)
		}
		podSpec.Volumes = append(podSpec.Volumes, volume)
		container.VolumeMounts = append(container.VolumeMounts, mount)
	}

	mount.MountPath = sidecar.VolumeMounts[index].MountPath
	sidecar.VolumeMounts[index] = mount
	return nil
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

func readinessProbeConfig(container *corev1.Container, timeoutSeconds int64) (captureconfig.ReadinessConfig, error) {
	probe := container.ReadinessProbe
	if probe == nil || probe.HTTPGet == nil {
		return captureconfig.ReadinessConfig{}, fmt.Errorf("container %q requires an HTTP readinessProbe for MCV capture", container.Name)
	}
	port, err := readinessProbePort(container, probe.HTTPGet.Port)
	if err != nil {
		return captureconfig.ReadinessConfig{}, err
	}
	scheme := string(probe.HTTPGet.Scheme)
	if scheme == "" {
		scheme = string(corev1.URISchemeHTTP)
	}
	host, err := readinessProbeHost(probe.HTTPGet.Host)
	if err != nil {
		return captureconfig.ReadinessConfig{}, fmt.Errorf("container %q readinessProbe host: %w", container.Name, err)
	}
	pathValue := probe.HTTPGet.Path
	if pathValue == "" {
		pathValue = "/"
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = kernelcacheconfig.DefaultKernelCacheMCVCaptureReadinessTimeoutSeconds
	}
	// A runtime that the kubelet gives longer to start would never be captured.
	if startup := startupProbeSeconds(container.StartupProbe); startup > 0 {
		timeoutSeconds = max(timeoutSeconds, startup+int64(probeOrDefault(probe.PeriodSeconds, 10)))
	}
	headers := make([]captureconfig.HTTPHeader, 0, len(probe.HTTPGet.HTTPHeaders))
	for _, header := range probe.HTTPGet.HTTPHeaders {
		headers = append(headers, captureconfig.HTTPHeader{Name: header.Name, Value: header.Value})
	}
	return captureconfig.ReadinessConfig{
		URL:                               fmt.Sprintf("%s://%s%s", strings.ToLower(scheme), net.JoinHostPort(host, port), pathValue),
		MCVCaptureReadinessTimeoutSeconds: timeoutSeconds,
		ProbeTimeoutSeconds:               int64(probeOrDefault(probe.TimeoutSeconds, 1)),
		HTTPHeaders:                       headers,
	}, nil
}

// startupProbeSeconds is how long the kubelet lets a container start before it restarts it.
func startupProbeSeconds(probe *corev1.Probe) int64 {
	if probe == nil {
		return 0
	}
	return int64(probe.InitialDelaySeconds) + int64(probeOrDefault(probe.PeriodSeconds, 10))*int64(probeOrDefault(probe.FailureThreshold, 3))
}

// probeOrDefault applies the API server's default to a probe field that a Pod in a unit test
// can leave unset.
func probeOrDefault(value, fallback int32) int32 {
	if value <= 0 {
		return fallback
	}
	return value
}

func readinessProbeHost(host string) (string, error) {
	if host == "" || strings.EqualFold(host, "localhost") {
		return "127.0.0.1", nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("must be localhost or a loopback address, got %q", host)
	}
	return ip.String(), nil
}

func readinessProbePort(container *corev1.Container, port intstr.IntOrString) (string, error) {
	if port.Type == intstr.Int {
		if port.IntValue() <= 0 {
			return "", fmt.Errorf("container %q readinessProbe requires a valid port", container.Name)
		}
		return strconv.Itoa(port.IntValue()), nil
	}
	if port.StrVal == "" {
		return "", fmt.Errorf("container %q readinessProbe requires a port", container.Name)
	}
	for _, declared := range container.Ports {
		if declared.Name == port.StrVal && declared.ContainerPort > 0 {
			return strconv.Itoa(int(declared.ContainerPort)), nil
		}
	}
	return "", fmt.Errorf("container %q readinessProbe references unknown named port %q", container.Name, port.StrVal)
}
