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

package captureconfig

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func TestCaptureConfigRoundTrip(t *testing.T) {
	want := CaptureConfig{
		Version:     CurrentVersion,
		CacheDir:    "/workspace/cache/0",
		TargetImage: "registry.example/team/cache:session",
		Capture: CaptureIdentity{
			Name:      "capture",
			Namespace: "team",
			SessionID: "session-id",
		},
		CachePaths: []v1alpha1.KernelCachePath{{
			ContainerName: "localmodelcache-container",
			ContainerPath: "/tmp/vllm",
			OCIPath:       "io.vllm.cache",
		}},
		ChangedAfter:   "2026-12-18T01:02:03Z",
		SizeLimitBytes: 8 << 30,
	}

	value, err := MarshalCaptureConfig(want)
	require.NoError(t, err)
	got, err := ParseCaptureConfig(value)
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func TestParseCaptureConfigRejectsUnsupportedVersion(t *testing.T) {
	// Version 1 was the sidecar's, which took a snapshot at its start.
	_, err := ParseCaptureConfig(`{"version":1}`)
	require.EqualError(t, err, "unsupported capture config version 1")
}

func TestMarshalCaptureConfigRejectsMissingRequiredFields(t *testing.T) {
	valid := CaptureConfig{
		Version:     CurrentVersion,
		CacheDir:    "/workspace/cache/0",
		TargetImage: "registry.example/team/cache:session",
		Capture: CaptureIdentity{
			Name:      "capture",
			Namespace: "team",
			SessionID: "session-id",
		},
		CachePaths: []v1alpha1.KernelCachePath{{
			ContainerName: "localmodelcache-container",
			ContainerPath: "/tmp/vllm",
			OCIPath:       "io.vllm.cache",
		}},
		ChangedAfter: "2026-12-18T01:02:03Z",
	}
	tests := []struct {
		name   string
		mutate func(*CaptureConfig)
		err    string
	}{
		{name: "cache dir", mutate: func(config *CaptureConfig) { config.CacheDir = "" }, err: "cacheDir is required"},
		{name: "target image", mutate: func(config *CaptureConfig) { config.TargetImage = "" }, err: "targetImage is required"},
		{name: "capture name", mutate: func(config *CaptureConfig) { config.Capture.Name = "" }, err: "capture.name is required"},
		{name: "capture namespace", mutate: func(config *CaptureConfig) { config.Capture.Namespace = "" }, err: "capture.namespace is required"},
		{name: "capture session", mutate: func(config *CaptureConfig) { config.Capture.SessionID = "" }, err: "capture.sessionID is required"},
		{name: "cache paths", mutate: func(config *CaptureConfig) { config.CachePaths = nil }, err: "cachePaths is required"},
		{name: "container name", mutate: func(config *CaptureConfig) { config.CachePaths[0].ContainerName = "" }, err: "cachePaths[0].containerName is required"},
		{name: "container path", mutate: func(config *CaptureConfig) { config.CachePaths[0].ContainerPath = "" }, err: "cachePaths[0].containerPath is required"},
		{name: "oci path", mutate: func(config *CaptureConfig) { config.CachePaths[0].OCIPath = "" }, err: "cachePaths[0].ociPath is required"},
		{name: "changed after", mutate: func(config *CaptureConfig) { config.ChangedAfter = "" }, err: "changedAfter is required"},
		{name: "changed after a time", mutate: func(config *CaptureConfig) { config.ChangedAfter = "yesterday" }, err: "changedAfter must be an RFC 3339 time"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config := valid
			config.CachePaths = append([]v1alpha1.KernelCachePath(nil), valid.CachePaths...)
			test.mutate(&config)
			_, err := MarshalCaptureConfig(config)
			require.EqualError(t, err, "marshal capture config: "+test.err)
		})
	}
}

func TestParseCaptureConfigRejectsMissingRequiredFields(t *testing.T) {
	_, err := ParseCaptureConfig(`{"version":2,"cacheDir":"/workspace/cache/0","targetImage":"registry.example/team/cache:session","capture":{"name":"capture","namespace":"team","sessionID":"session-id"}}`)
	require.EqualError(t, err, "parse capture config: cachePaths is required")
}

func TestParseCaptureConfigRejectsInvalidJSON(t *testing.T) {
	_, err := ParseCaptureConfig(`{"version":2,`)
	require.Error(t, err)
}
