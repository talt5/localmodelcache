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

package captureconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	// PlanEnv carries the capture plan in the environment of the linker init container. Nothing
	// can change the containers of a Pod after admission, unlike its annotations.
	PlanEnv = "KERNEL_CACHE_CAPTURE_PLAN"
	// PlanVersion is the version of the capture plan's JSON.
	PlanVersion = 1
)

// Plan is what the webhook decides about the capture of a Pod at admission. The controller starts
// the capture container from it once the runtime is ready.
type Plan struct {
	Version int `json:"version"`
	// TargetImage is the image that the capture is pushed to, before the controller adds the GPU
	// model to its tag.
	TargetImage string `json:"targetImage"`
	// CachePaths are the cache folders of the runtime. The first one is captured.
	CachePaths []v1alpha1.KernelCachePath `json:"cachePaths"`
	// Volumes are the Pod volume of each cache path, and the folder of it that the runtime mounts.
	Volumes []Volume `json:"volumes"`
	// RuntimeInfo identifies the runtime as the webhook saw it. The platform can change the Pod
	// after the webhook: OpenShift sets its user.
	RuntimeInfo RuntimeInfo `json:"runtimeInfo"`
}

// Volume is a volume of the Pod and the folder of it at a cache path.
type Volume struct {
	Name    string `json:"name"`
	SubPath string `json:"subPath,omitempty"`
}

// MarshalPlan checks and serializes a capture plan.
func MarshalPlan(plan Plan) (string, error) {
	if err := validatePlan(plan); err != nil {
		return "", fmt.Errorf("capture plan: %w", err)
	}
	data, err := json.Marshal(plan)
	if err != nil {
		return "", fmt.Errorf("capture plan: %w", err)
	}
	return string(data), nil
}

// ParsePlan parses and checks a capture plan.
func ParsePlan(value string) (Plan, error) {
	var plan Plan
	if err := decode(value, &plan); err != nil {
		return plan, fmt.Errorf("capture plan: %w", err)
	}
	if err := validatePlan(plan); err != nil {
		return plan, fmt.Errorf("capture plan: %w", err)
	}
	return plan, nil
}

// PlanOf returns the capture plan of a Pod, which only its linker carries. found is false for a
// Pod that does not capture.
func PlanOf(pod *corev1.Pod) (plan Plan, found bool, err error) {
	for _, container := range pod.Spec.InitContainers {
		if container.Name != gpumodel.LinkerContainerName {
			continue
		}
		for _, env := range container.Env {
			if env.Name == PlanEnv {
				plan, err := ParsePlan(env.Value)
				return plan, true, err
			}
		}
	}
	return Plan{}, false, nil
}

func validatePlan(plan Plan) error {
	if plan.Version != PlanVersion {
		return fmt.Errorf("unsupported capture plan version %d", plan.Version)
	}
	if plan.TargetImage == "" {
		return errors.New("targetImage is required")
	}
	if len(plan.CachePaths) == 0 {
		return errors.New("cachePaths is required")
	}
	if len(plan.Volumes) != len(plan.CachePaths) {
		return errors.New("volumes must name the volume of each cache path")
	}
	for index, volume := range plan.Volumes {
		if volume.Name == "" {
			return fmt.Errorf("volumes[%d].name is required", index)
		}
		if subPath := volume.SubPath; subPath != "" && (path.IsAbs(subPath) || path.Clean(subPath) == ".." || strings.HasPrefix(path.Clean(subPath), "../")) {
			return fmt.Errorf("volumes[%d].subPath must be a relative path inside the volume", index)
		}
	}
	return nil
}
