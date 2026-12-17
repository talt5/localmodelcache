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

package gpumodel

import (
	"encoding/json"

	corev1 "k8s.io/api/core/v1"
)

// LinkerContainerName is the init container that loads the kernel cache of the node's GPU model.
const LinkerContainerName = "kernel-cache-linker"

// Decision is what the linker found and did on the node. It is the linker's termination message,
// and the capture sidecar reads it from a file.
type Decision struct {
	// GPUModel is the model of the GPU, empty on a node without an NVIDIA GPU.
	GPUModel string `json:"gpuModel"`
	// Identified is false when the linker cannot tell which GPU model the Pod got. Then it loads
	// no cache, and the Pod captures none.
	Identified bool `json:"identified"`
	// KernelCache is the namespace and name of the cache that it loaded, if any.
	KernelCache string `json:"kernelCache"`
	// Message says why it loaded none of the caches that the Pod has.
	Message string `json:"message"`
}

// DecisionOf returns the linker's decision from the status of a Pod. done is false while the
// linker has not finished. A linker of an earlier release finishes without a decision.
func DecisionOf(pod *corev1.Pod) (decision *Decision, done bool) {
	for index := range pod.Status.InitContainerStatuses {
		status := &pod.Status.InitContainerStatuses[index]
		if status.Name != LinkerContainerName {
			continue
		}
		terminated := status.State.Terminated
		if terminated == nil || terminated.ExitCode != 0 {
			return nil, false
		}
		parsed := &Decision{}
		if err := json.Unmarshal([]byte(terminated.Message), parsed); err != nil {
			return nil, true
		}
		return parsed, true
	}
	return nil, false
}
