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

// Package captureconfig defines the JSON contracts between the kernel cache webhook, the
// controller and the capture container.
package captureconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

const (
	// CurrentVersion is the capture configuration wire format version. Version 1 was the
	// sidecar's, which took a snapshot of the cache folder when it started.
	CurrentVersion = 2

	// CaptureModeEnv makes the capture image run the capture program.
	CaptureModeEnv = "MCV_CAPTURE_MODE"
	// CaptureConfigEnv contains the JSON capture configuration.
	CaptureConfigEnv = "MCV_CAPTURE_CONFIG"
)

// CaptureConfig is what the controller tells the capture container about one capture session.
type CaptureConfig struct {
	// Version identifies the JSON wire format used by the capture container.
	Version int `json:"version"`
	// CacheDir is the mounted cache directory that MCV snapshots and packages.
	CacheDir string `json:"cacheDir"`
	// TargetImage is the OCI image destination for the captured cache.
	TargetImage string `json:"targetImage"`
	// Capture identifies the KernelCacheCapture resource and capture session.
	Capture CaptureIdentity `json:"capture"`
	// CachePaths describes the cache directories included in the captured image.
	CachePaths []v1alpha1.KernelCachePath `json:"cachePaths"`
	// ChangedAfter is an RFC 3339 time before the runtime started: what changed in the cache
	// folder after it is the runtime's.
	ChangedAfter string `json:"changedAfter"`
	// SizeLimitBytes is the most that the image may hold, after the files that the capture leaves
	// out. A larger cache fails the capture with CacheTooLarge. 0 means no limit.
	SizeLimitBytes int64 `json:"sizeLimitBytes,omitempty"`
}

// CaptureIdentity identifies a capture session.
type CaptureIdentity struct {
	// Name is the name of the KernelCacheCapture resource.
	Name string `json:"name"`
	// Namespace is the namespace of the KernelCacheCapture resource.
	Namespace string `json:"namespace"`
	// SessionID identifies the active capture attempt for the resource.
	SessionID string `json:"sessionID"`
}

// RuntimeInfo identifies the runtime as the webhook saw it, and goes into the identity of the
// captured cache.
type RuntimeInfo struct {
	// RuntimeImage is the runtime container's image. The running Pod can name another reference to
	// it: policy engines such as Kyverno replace a tag with its digest after the webhook.
	RuntimeImage string `json:"runtimeImage,omitempty"`
	// CommandHash identifies the runtime container command.
	CommandHash string `json:"commandHash,omitempty"`
	// ArgsHash identifies the runtime container arguments.
	ArgsHash string `json:"argsHash,omitempty"`
	// ModelURIHash identifies the model URI used by the workload.
	ModelURIHash string `json:"modelURIHash,omitempty"`
	// RuntimeArgsHash identifies the runtime arguments that can change compiled kernels.
	RuntimeArgsHash string `json:"runtimeArgsHash,omitempty"`
	// RuntimeEnvHash identifies the runtime environment and user that can change them. The
	// controller cannot read it from the Pod, which the platform changes after the webhook:
	// OpenShift sets the user.
	RuntimeEnvHash string `json:"runtimeEnvHash,omitempty"`
	// LeaderRuntimeHash identifies the runtime of the leader of the Pod's multi-node group. It is
	// empty for a Pod without a group.
	LeaderRuntimeHash string `json:"leaderRuntimeHash,omitempty"`
}

// MarshalCaptureConfig serializes and validates a capture configuration.
func MarshalCaptureConfig(config CaptureConfig) (string, error) {
	if config.Version == 0 {
		config.Version = CurrentVersion
	}
	if err := validateCaptureConfig(config); err != nil {
		return "", fmt.Errorf("marshal capture config: %w", err)
	}
	data, err := json.Marshal(config)
	if err != nil {
		return "", fmt.Errorf("marshal capture config: %w", err)
	}
	return string(data), nil
}

// ParseCaptureConfig parses and validates a capture configuration.
func ParseCaptureConfig(value string) (CaptureConfig, error) {
	var config CaptureConfig
	if err := decode(value, &config); err != nil {
		return config, fmt.Errorf("parse capture config: %w", err)
	}
	if config.Version != CurrentVersion {
		return config, fmt.Errorf("unsupported capture config version %d", config.Version)
	}
	if err := validateCaptureConfig(config); err != nil {
		return config, fmt.Errorf("parse capture config: %w", err)
	}
	return config, nil
}

func validateCaptureConfig(config CaptureConfig) error {
	if config.CacheDir == "" {
		return errors.New("cacheDir is required")
	}
	if config.TargetImage == "" {
		return errors.New("targetImage is required")
	}
	if config.Capture.Name == "" {
		return errors.New("capture.name is required")
	}
	if config.Capture.Namespace == "" {
		return errors.New("capture.namespace is required")
	}
	if config.Capture.SessionID == "" {
		return errors.New("capture.sessionID is required")
	}
	if len(config.CachePaths) == 0 {
		return errors.New("cachePaths is required")
	}
	for index, cachePath := range config.CachePaths {
		if cachePath.ContainerName == "" {
			return fmt.Errorf("cachePaths[%d].containerName is required", index)
		}
		if cachePath.ContainerPath == "" {
			return fmt.Errorf("cachePaths[%d].containerPath is required", index)
		}
		if cachePath.OCIPath == "" {
			return fmt.Errorf("cachePaths[%d].ociPath is required", index)
		}
	}
	if config.ChangedAfter == "" {
		return errors.New("changedAfter is required")
	}
	if _, err := time.Parse(time.RFC3339Nano, config.ChangedAfter); err != nil {
		return errors.New("changedAfter must be an RFC 3339 time")
	}
	return nil
}

func decode(value string, target any) error {
	if strings.TrimSpace(value) == "" {
		return errors.New("value is empty")
	}
	if err := json.Unmarshal([]byte(value), target); err != nil {
		return err
	}
	return nil
}
