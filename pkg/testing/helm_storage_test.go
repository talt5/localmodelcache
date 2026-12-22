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

package testing

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/credentials"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

func renderConfigMap(t *testing.T, sets ...string) *corev1.ConfigMap {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not installed")
	}
	configMap := &corev1.ConfigMap{}
	require.True(t, findObject(t, renderInNamespace(t, helm, "localmodelcache", sets...), "ConfigMap", "localmodelcache-config", configMap))
	return configMap
}

func TestChartStorageSettings(t *testing.T) {
	const storage = "localmodelcache.storage."
	for name, tc := range map[string]struct {
		sets       []string
		hosts      []string
		accelerate string
	}{
		"default": {hosts: []string{}},
		"unset":   {sets: []string{storage + "allowedPrivateHosts=null"}, hosts: []string{}},
		"set": {
			sets:       []string{storage + "allowedPrivateHosts={git.corp.example,*.blob.core.windows.net}", storage + "s3.useAccelerate=true"},
			hosts:      []string{"git.corp.example", "*.blob.core.windows.net"},
			accelerate: "true",
		},
	} {
		t.Run(name, func(t *testing.T) {
			configMap := renderConfigMap(t, tc.sets...)
			initializer, err := localmodelcache.GetStorageInitializerConfigs(configMap)
			require.NoError(t, err)
			require.Equal(t, tc.hosts, initializer.AllowedPrivateHosts)
			credentialConfig, err := credentials.GetCredentialConfig(configMap)
			require.NoError(t, err)
			require.Equal(t, tc.accelerate, credentialConfig.S3.S3UseAccelerate)
		})
	}
}

// The prefetch image has a tag by default, and an image can have only one.
func TestChartPrefetchImage(t *testing.T) {
	const kernelCache = "localmodelcache.kernelcache."
	digest := "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	for name, tc := range map[string]struct{ image, tag, want string }{
		"default":            {want: "registry.access.redhat.com/ubi9/ubi-minimal:latest"},
		"tag":                {tag: "9.8", want: "registry.access.redhat.com/ubi9/ubi-minimal:9.8"},
		"image":              {image: "registry.example:5000/ubi", want: "registry.example:5000/ubi"},
		"image and tag":      {image: "registry.example:5000/ubi", tag: "9.8", want: "registry.example:5000/ubi:9.8"},
		"tagged image":       {image: "registry.example:5000/ubi:9.7", want: "registry.example:5000/ubi:9.7"},
		"tagged image, tag":  {image: "registry.example:5000/ubi:9.7", tag: "9.8", want: "registry.example:5000/ubi:9.8"},
		"pinned image":       {image: "registry.example/ubi@" + digest, want: "registry.example/ubi@" + digest},
		"pinned image, tag":  {image: "registry.example/ubi@" + digest, tag: "9.8", want: "registry.example/ubi:9.8"},
		"tag and digest too": {image: "registry.example/ubi:9.7@" + digest, tag: "9.8", want: "registry.example/ubi:9.8"},
	} {
		t.Run(name, func(t *testing.T) {
			var sets []string
			if tc.image != "" {
				sets = append(sets, kernelCache+"prefetchImage="+tc.image)
			}
			if tc.tag != "" {
				sets = append(sets, kernelCache+"prefetchTag="+tc.tag)
			}
			config, err := kernelcacheconfig.NewKernelCacheConfig(renderConfigMap(t, sets...))
			require.NoError(t, err)
			require.Equal(t, tc.want, config.PrefetchImage)
		})
	}
}

// The controllers and the storage initializer agree on names that only the two sources hold.
func TestStorageInitializerReadsTheVariablesOfDownloadJobs(t *testing.T) {
	source, err := os.ReadFile("../../python/storage/localmodelcache_storage/localmodelcache_storage.py")
	require.NoError(t, err)
	for _, variable := range []string{
		constants.AllowedPrivateHostsEnvVarKey, constants.CaBundleConfigMapNameEnvVarKey, constants.CaBundleVolumeMountPathEnvVarKey,
		credentials.OciFetchDockerConfigPathEnvVar, credentials.OciInsecureRegistryEnvVar,
	} {
		require.Contains(t, string(source), `"`+variable+`"`)
	}
}
