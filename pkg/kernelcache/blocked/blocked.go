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
// Package blocked tells when the kernel cache keeps a Pod from starting, and remembers it for the
// next Pods. The kernel cache only saves time, so no problem with it may cost a Pod its start: the
// controller replaces such a Pod, and the webhook leaves the kernel cache out of the next ones.
package blocked

import (
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	// linkerTimeout is how long the linker may run. It takes seconds, so one that takes this long
	// hangs.
	linkerTimeout = 10 * time.Minute
	// nodeTimeout is how long a node may take to get a cache before it counts as one that cannot.
	nodeTimeout = 10 * time.Minute
	// crashLimit is how often the kubelet restarts a runtime before the kernel cache is a suspect.
	crashLimit = 3
	// shortRun is how long a container runs at most for the kubelet to see its crashes as a loop.
	shortRun = 10 * time.Minute
)

// Reason returns why the kernel cache keeps the containers of a Pod from starting, or nothing when
// it does not. Only the webhook adds the linker, so whatever stops it is the kernel cache's: its own
// image, or the image of a cache, which the kubelet pulls before the first container that mounts it
// starts. The runtime mounts the caches as well, and the kubelet looks for their images again each
// time that it restarts the runtime.
//
// The kubelet stops the linker of a Pod that is being deleted, so its exit code says nothing then. An
// image that it waits for is missing for the next Pod as well.
func Reason(pod *corev1.Pod, now time.Time) string {
	if linker := linkerStatus(pod); linker != nil {
		state := linker.State
		switch {
		case waits(state):
			return describe("the init container "+linker.Name, state.Waiting.Reason, state.Waiting.Message)
		case state.Terminated != nil && state.Terminated.ExitCode != 0 && pod.DeletionTimestamp == nil:
			return describe("the init container "+linker.Name, state.Terminated.Reason, fmt.Sprintf("exit code %d", state.Terminated.ExitCode))
		case state.Running != nil && now.Sub(state.Running.StartedAt.Time) >= linkerTimeout:
			return fmt.Sprintf("the init container %s runs for more than %s", linker.Name, linkerTimeout)
		}
	}
	images := cacheVolumes(pod)
	for index := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[index]
		if !waits(status.State) {
			continue
		}
		for _, image := range images {
			if strings.Contains(status.State.Waiting.Message, image) {
				return describe("the container "+status.Name, status.State.Waiting.Reason, status.State.Waiting.Message)
			}
		}
	}
	return ""
}

// CrashReason returns why the kernel cache may be what makes the runtime of a Pod crash again and
// again, or nothing. The runtime has not come up with it: it was never ready, or ends soon after each
// start. That can be the cache that it loaded, or a file that it broke itself: the webhook gives the
// runtime a cache folder that outlives its containers, so a runtime that was killed while it wrote a
// file finds it at each start. Whether it is the kernel cache, only a Pod without it can tell.
func CrashReason(pod *corev1.Pod) string {
	decision, done := gpumodel.DecisionOf(pod)
	if !done {
		return ""
	}
	for index := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[index]
		if status.State.Waiting == nil || status.State.Waiting.Reason != "CrashLoopBackOff" || status.RestartCount < crashLimit || !usesKernelCache(pod, status.Name) {
			continue
		}
		last := status.LastTerminationState.Terminated
		if last != nil && last.FinishedAt.Sub(last.StartedAt.Time) >= shortRun && wasReady(pod) {
			continue
		}
		with := "the cache folder that the kernel cache gave it"
		if decision != nil && decision.KernelCache != "" {
			with = "KernelCache " + decision.KernelCache
		}
		reason := fmt.Sprintf("the container %s crashed %d times with %s", status.Name, status.RestartCount+1, with)
		if last != nil {
			reason += fmt.Sprintf(", the last time with exit code %d", last.ExitCode)
		}
		return reason
	}
	return ""
}

// usesKernelCache reports whether the webhook gave a container of a Pod a kernel cache, or a folder
// to capture one from.
func usesKernelCache(pod *corev1.Pod, containerName string) bool {
	if mountsAny(pod, containerName, cacheVolumes(pod)) {
		return true
	}
	plan, found, err := captureconfig.PlanOf(pod)
	return found && err == nil && slices.ContainsFunc(plan.CachePaths, func(cachePath v1alpha1.KernelCachePath) bool {
		return cachePath.ContainerName == containerName
	})
}

// wasReady reports whether a Pod was ready since its linker ended. The kubelet changes the time of the
// condition only with its status.
func wasReady(pod *corev1.Pod) bool {
	linker := linkerStatus(pod)
	if linker == nil || linker.State.Terminated == nil {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.LastTransitionTime.After(linker.State.Terminated.FinishedAt.Time)
		}
	}
	return false
}

// WaitsForLinker reports whether a Pod is on a node and its linker has not started.
func WaitsForLinker(pod *corev1.Pod) bool {
	if pod.Spec.NodeName == "" || !hasLinker(pod) {
		return false
	}
	linker := linkerStatus(pod)
	return linker == nil || (linker.State.Running == nil && linker.State.Terminated == nil)
}

// Started reports whether the containers of a Pod started, after its linker if it has one.
func Started(pod *corev1.Pod) bool {
	if linker := linkerStatus(pod); hasLinker(pod) && (linker == nil || linker.State.Terminated == nil || linker.State.Terminated.ExitCode != 0) {
		return false
	}
	for index := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[index].State.Waiting != nil {
			return false
		}
	}
	return len(pod.Status.ContainerStatuses) > 0
}

// NodeProblem returns why a Pod with a cache may not start on a node, from what the node's agent
// says about the cache, or nothing. The agent tries the image of each cache in a Pod of its own.
func NodeProblem(info v1alpha1.KernelCacheNodeCacheInfo, now time.Time) string {
	switch info.State {
	case v1alpha1.KernelCacheNodePreparationStateReady:
		return ""
	case v1alpha1.KernelCacheNodePreparationStateError:
		if info.Message == "" {
			return "its preparation failed"
		}
		return info.Message
	default:
		if info.LastUpdate.IsZero() || now.Sub(info.LastUpdate.Time) < nodeTimeout {
			return ""
		}
		return fmt.Sprintf("it still waits for it after %s", nodeTimeout)
	}
}

func hasLinker(pod *corev1.Pod) bool {
	for index := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[index].Name == gpumodel.LinkerContainerName {
			return true
		}
	}
	return false
}

func linkerStatus(pod *corev1.Pod) *corev1.ContainerStatus {
	for index := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[index].Name == gpumodel.LinkerContainerName {
			return &pod.Status.InitContainerStatuses[index]
		}
	}
	return nil
}

// waits reports whether a container waits for something else than its turn. The kubelet and the
// container runtimes have many reasons for one that cannot start, and add new ones.
func waits(state corev1.ContainerState) bool {
	if state.Waiting == nil {
		return false
	}
	switch state.Waiting.Reason {
	case "", "PodInitializing", "ContainerCreating":
		return false
	default:
		return true
	}
}

// cacheVolumes are the image volumes of the kernel caches of a Pod, which its linker mounts.
func cacheVolumes(pod *corev1.Pod) map[string]string {
	images := map[string]string{}
	for _, volume := range pod.Spec.Volumes {
		if volume.Image != nil && volume.Image.Reference != "" && mountsAny(pod, gpumodel.LinkerContainerName, map[string]string{volume.Name: ""}) {
			images[volume.Name] = volume.Image.Reference
		}
	}
	return images
}

// mountsAny reports whether a container of a Pod mounts one of the volumes.
func mountsAny(pod *corev1.Pod, containerName string, volumes map[string]string) bool {
	for _, containers := range [][]corev1.Container{pod.Spec.InitContainers, pod.Spec.Containers} {
		for index := range containers {
			if containers[index].Name != containerName {
				continue
			}
			for _, mount := range containers[index].VolumeMounts {
				if _, found := volumes[mount.Name]; found {
					return true
				}
			}
		}
	}
	return false
}

// maxMessageLength keeps the message of a container runtime, which can repeat a long image name
// five times, from filling the note of an event.
const maxMessageLength = 400

func describe(what, reason, message string) string {
	if len(message) > maxMessageLength {
		message = strings.ToValidUTF8(message[:maxMessageLength], "") + "..."
	}
	if message == "" {
		return fmt.Sprintf("%s does not start: %s", what, reason)
	}
	return fmt.Sprintf("%s does not start: %s: %s", what, reason, message)
}
