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

package reconcilers

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/utils/ptr"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/podconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
)

const (
	// captureContainerPrefix starts the name of the container that captures one session. The
	// session in its name makes adding it again harmless: Kubernetes refuses to change an
	// ephemeral container.
	captureContainerPrefix = "kernel-cache-capture-"
	// captureCacheRoot is where the capture container mounts the volumes of the cache paths.
	captureCacheRoot = "/workspace/cache"
	// captureStartTimeout is how long a capture container may fail to start, such as when its
	// image cannot be pulled, before its session fails and another Pod captures.
	captureStartTimeout = 5 * time.Minute
	// captureTimeout bounds a session. The capture program ends itself before it.
	captureTimeout = time.Hour
	// captureCheckInterval is how often a Pod checks its capture, and renews its registry token.
	captureCheckInterval = time.Minute
	// conflictRetryInterval is how soon the controller adds the capture container again after
	// the Pod changed under it.
	conflictRetryInterval = time.Second
	// captureGOMAXPROCS keeps the capture to a few threads next to the runtime: an ephemeral
	// container has no CPU limit, so Go would start one thread for each CPU of the node.
	captureGOMAXPROCS = "2"
	// The termination message of a container holds at most 4096 bytes.
	maxCaptureMessageLength = 1024
	// runtimeResultStartedAtKey is when the controller claimed the capture for the session.
	runtimeResultStartedAtKey = "startedAt"
)

// captureStartFailures are the reasons for which a container that waits will not start by itself.
var captureStartFailures = map[string]bool{
	"ErrImagePull":               true,
	"ImagePullBackOff":           true,
	"ErrImageNeverPull":          true,
	"InvalidImageName":           true,
	"CreateContainerConfigError": true,
	"CreateContainerError":       true,
	"RunContainerError":          true,
}

// captureContainerName returns the name of the container that captures a session.
func captureContainerName(sessionID string) string {
	return captureContainerPrefix + sessionID
}

// runtimeReady reports whether the runtime container passed its readiness checks. vLLM is ready
// once it compiled the kernels of the model.
func runtimeReady(pod *corev1.Pod, containerName string) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == containerName {
			return status.Ready && status.State.Running != nil
		}
	}
	return false
}

// runtimeStart returns a time before the runtime container started, and after the init
// containers, which include the linker, finished: what changed in the cache folder after it is
// the runtime's. It is the end of the last init container, or the start of the Pod.
func runtimeStart(pod *corev1.Pod) (time.Time, bool) {
	var start time.Time
	for _, status := range pod.Status.InitContainerStatuses {
		if terminated := status.State.Terminated; terminated != nil && terminated.FinishedAt.After(start) {
			start = terminated.FinishedAt.Time
		}
	}
	if start.IsZero() && pod.Status.StartTime != nil {
		start = pod.Status.StartTime.Time
	}
	return start, !start.IsZero()
}

// sessionStart returns when the controller claimed the capture for its session. A session of an
// earlier release has no such time.
func sessionStart(capture *v1alpha1.KernelCacheCapture) (time.Time, bool) {
	started, err := time.Parse(time.RFC3339, capture.Status.RuntimeResult[runtimeResultStartedAtKey])
	return started, err == nil
}

// hasCaptureContainer reports whether the Pod has captured, or tried to.
func hasCaptureContainer(pod *corev1.Pod) bool {
	for _, container := range pod.Spec.EphemeralContainers {
		if strings.HasPrefix(container.Name, captureContainerPrefix) {
			return true
		}
	}
	return false
}

// hasEphemeralContainer reports whether the Pod has an ephemeral container of that name.
func hasEphemeralContainer(pod *corev1.Pod, name string) bool {
	for _, container := range pod.Spec.EphemeralContainers {
		if container.Name == name {
			return true
		}
	}
	return false
}

// captureContainer returns the container that captures the session in the Pod. It reads the
// cache folder of the runtime, as the runtime's user, packs what changed in it since the
// runtime started, pushes it, writes its result to its termination message and exits. As an
// ephemeral container it has no resources, which nothing counts, and it never restarts or makes
// the Pod unready.
func captureContainer(
	pod *corev1.Pod,
	plan captureconfig.Plan,
	capture *v1alpha1.KernelCacheCapture,
	sessionID string,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (corev1.EphemeralContainer, error) {
	runtime := findContainer(pod.Spec.Containers, plan.CachePaths[0].ContainerName)
	if runtime == nil {
		return corev1.EphemeralContainer{}, fmt.Errorf("the Pod has no container %q", plan.CachePaths[0].ContainerName)
	}
	if !podHasVolume(pod, plan.Volumes[0].Name) {
		return corev1.EphemeralContainer{}, fmt.Errorf("the Pod has no volume %q", plan.Volumes[0].Name)
	}
	start, known := runtimeStart(pod)
	if !known {
		return corev1.EphemeralContainer{}, errors.New("the Pod has not started")
	}
	mountPath := path.Join(captureCacheRoot, "0")
	value, err := captureconfig.MarshalCaptureConfig(captureconfig.CaptureConfig{
		Version:     captureconfig.CurrentVersion,
		CacheDir:    path.Join(mountPath, plan.Volumes[0].SubPath),
		TargetImage: capture.Spec.TargetImage,
		Capture: captureconfig.CaptureIdentity{
			Name:      capture.Name,
			Namespace: capture.Namespace,
			SessionID: sessionID,
		},
		CachePaths:     plan.CachePaths,
		ChangedAfter:   start.UTC().Format(time.RFC3339Nano),
		SizeLimitBytes: cfg.CaptureSizeLimitBytes(),
	})
	if err != nil {
		return corev1.EphemeralContainer{}, err
	}
	container := corev1.Container{
		Name:            captureContainerName(sessionID),
		Image:           cfg.MCVImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{Name: captureconfig.CaptureModeEnv, Value: "true"},
			{Name: captureconfig.CaptureConfigEnv, Value: value},
			{Name: "GOMAXPROCS", Value: captureGOMAXPROCS},
		},
		// An ephemeral container cannot mount a folder of a volume, so it mounts the volume and
		// reads the folder in it.
		VolumeMounts:             []corev1.VolumeMount{{Name: plan.Volumes[0].Name, MountPath: mountPath, ReadOnly: true}},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext:          runtimeReaderSecurityContext(pod, runtime),
	}
	// The Pod has the registry access volume of the settings it was admitted with.
	registry := corev1.PodSpec{}
	if err := podconfig.ApplyCaptureRegistry(&registry, &container, cfg.Registry, pod.Annotations[registryauth.AccessSecretAnnotation]); err != nil {
		return corev1.EphemeralContainer{}, fmt.Errorf("the Pod was admitted with other registry settings: %w", err)
	}
	for _, volume := range registry.Volumes {
		if !podHasEqualVolume(pod, volume) {
			return corev1.EphemeralContainer{}, fmt.Errorf("the Pod was admitted with other registry settings: its volume %q is missing or differs", volume.Name)
		}
	}
	return corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon(container)}, nil
}

// runtimeReaderSecurityContext is the security context of a container that reads the runtime's
// cache folder: the runtime's user.
func runtimeReaderSecurityContext(pod *corev1.Pod, runtime *corev1.Container) *corev1.SecurityContext {
	securityContext := podconfig.InjectedSecurityContext(runtime)
	if user, nonRoot := podconfig.RuntimeUser(pod, runtime); user == nil && !nonRoot {
		// The runtime runs as its image's user, root in the vLLM and SGLang images, and some
		// files it writes are readable by their owner only: torch 2.14 saves vLLM's compiled
		// model 0600, and the CUDA driver makes its cache directory 0700. On OpenShift the
		// runtime has the user that the platform gave it by now.
		securityContext.RunAsUser = ptr.To[int64](0)
	}
	return securityContext
}

func podHasVolume(pod *corev1.Pod, name string) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == name {
			return true
		}
	}
	return false
}

func podHasEqualVolume(pod *corev1.Pod, want corev1.Volume) bool {
	for _, volume := range pod.Spec.Volumes {
		if volume.Name != want.Name {
			continue
		}
		// The API server adds defaults that the webhook does not set, such as the mode of a
		// projected volume: compare what the webhook sets.
		if volume.Projected != nil && want.Projected != nil {
			return equality.Semantic.DeepEqual(volume.Projected.Sources, want.Projected.Sources)
		}
		return equality.Semantic.DeepEqual(volume.VolumeSource, want.VolumeSource)
	}
	return false
}

// captureContainerResult returns the result of the session's capture container once it is
// known: what the container wrote when it ended, or why it failed to start or to finish.
func captureContainerResult(pod *corev1.Pod, sessionID string, started, now time.Time) (map[string]string, bool) {
	name := captureContainerName(sessionID)
	var status *corev1.ContainerStatus
	for index := range pod.Status.EphemeralContainerStatuses {
		if pod.Status.EphemeralContainerStatuses[index].Name == name {
			status = &pod.Status.EphemeralContainerStatuses[index]
		}
	}
	if status != nil && status.State.Terminated != nil {
		return terminatedCaptureResult(status.State.Terminated), true
	}
	elapsed := now.Sub(started)
	if status != nil && status.State.Waiting != nil && captureStartFailures[status.State.Waiting.Reason] && elapsed >= captureStartTimeout {
		waiting := status.State.Waiting
		return failedCaptureResult(fmt.Sprintf("the capture container did not start in %s: %s: %s", captureStartTimeout, waiting.Reason, waiting.Message)), true
	}
	if elapsed >= captureTimeout {
		return failedCaptureResult(fmt.Sprintf("the capture did not finish in %s", captureTimeout)), true
	}
	return nil, false
}

// terminatedCaptureResult reads what the capture program wrote to its termination message.
func terminatedCaptureResult(terminated *corev1.ContainerStateTerminated) map[string]string {
	var reported map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(terminated.Message)), &reported) == nil {
		result := map[string]string{}
		for key, value := range reported {
			switch typed := value.(type) {
			case string:
				result[key] = typed
			case float64:
				result[key] = strconv.FormatFloat(typed, 'f', -1, 64)
			case bool:
				result[key] = strconv.FormatBool(typed)
			}
		}
		switch result[runtimeResultStateKey] {
		case runtimeResultSucceededState, runtimeResultUnchangedState, runtimeResultFailedState:
			if message := result[runtimeResultMessageKey]; len(message) > maxCaptureMessageLength {
				result[runtimeResultMessageKey] = message[:maxCaptureMessageLength]
			}
			return result
		}
	}
	if terminated.Reason == "OOMKilled" {
		return failedCaptureResult("the capture container ran out of the Pod's memory")
	}
	message := strings.TrimSpace(terminated.Message)
	if len(message) > maxCaptureMessageLength {
		message = "..." + message[len(message)-maxCaptureMessageLength:]
	}
	return failedCaptureResult(fmt.Sprintf("the capture container ended with exit code %d (%s): %s", terminated.ExitCode, terminated.Reason, message))
}

func failedCaptureResult(message string) map[string]string {
	return map[string]string{
		runtimeResultStateKey:   runtimeResultFailedState,
		runtimeResultReasonKey:  kernelCacheCaptureReasonFailed,
		runtimeResultMessageKey: message,
	}
}

// captureResultStatus is the runtime result of a session that ended, with what the controller
// knows about it. claimed is what the controller recorded when the Pod claimed the capture.
func captureResultStatus(result map[string]string, plan captureconfig.Plan, session *v1alpha1.KernelCacheCaptureSession, claimed map[string]string) (map[string]string, error) {
	cachePaths, err := json.Marshal(plan.CachePaths)
	if err != nil {
		return nil, err
	}
	runtimeInfo, err := json.Marshal(plan.RuntimeInfo)
	if err != nil {
		return nil, err
	}
	status := make(map[string]string, len(result)+6)
	for key, value := range result {
		status[key] = value
	}
	status[runtimeResultCachePathsKey] = string(cachePaths)
	status[runtimeResultRuntimeInfoKey] = string(runtimeInfo)
	status[runtimeResultSourcePodNameKey] = session.PodName
	status[runtimeResultCaptureSessionIDKey] = session.ID
	for _, key := range []string{runtimeResultSourcePodUIDKey, runtimeResultStartedAtKey} {
		if value := claimed[key]; value != "" {
			status[key] = value
		}
	}
	return status, nil
}

// inRepository reports whether an image reference names an image of the target's repository.
func inRepository(reference, target string) bool {
	parsed, err := name.NewDigest(reference)
	if err != nil {
		return false
	}
	targetReference, err := name.ParseReference(target)
	if err != nil {
		return false
	}
	return parsed.Context().Name() == targetReference.Context().Name()
}
