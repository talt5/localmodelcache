/*
Copyright 2025 The KServe Authors.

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

package constants

import (
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKernelCacheCaptureRevisionName(t *testing.T) {
	assert.Equal(t, "qwen-kcc-669889f77f", KernelCacheCaptureRevisionName("qwen", "669889f77f", ""))

	name := KernelCacheCaptureRevisionName(strings.Repeat("q", 60), "669889f77f", "")
	assert.Len(t, name, 63)
	assert.True(t, strings.HasSuffix(name, "-kcc-669889f77f"))
	assert.NotEqual(t, name, KernelCacheCaptureRevisionName(strings.Repeat("q", 59)+"x", "669889f77f", ""))

	assert.Equal(t, "qwen-kcc-669889f77f-tesla-t4", KernelCacheCaptureRevisionName("qwen", "669889f77f", "Tesla T4"))
	name = KernelCacheCaptureRevisionName(strings.Repeat("q", 60), "669889f77f", "NVIDIA A100-SXM4-80GB MIG 1g.10gb")
	assert.Len(t, name, 63)
	assert.NotEqual(t, name, KernelCacheCaptureRevisionName(strings.Repeat("q", 60), "669889f77f", "NVIDIA A100-SXM4-80GB MIG 2g.20gb"))
}

func TestKernelCacheTargetImage(t *testing.T) {
	assert.Equal(t, "registry.example:5000/test/kernel-cache-qwen:capture-id", KernelCacheTargetImage("registry.example:5000/", "test", "qwen", "capture-id"))
	name63 := strings.Repeat("q", 63)
	assert.Equal(t, "registry.example:5000/test/kernel-cache-"+name63+":capture-id", KernelCacheTargetImage("registry.example:5000", "test", name63, "capture-id"))
}

// Clients refuse a registry and repository of more than 255 characters, and a Deployment's name
// alone can have 253.
func TestKernelCacheTargetImageOfALongName(t *testing.T) {
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 192)
	image := KernelCacheTargetImage("image-registry.openshift-image-registry.svc:5000", strings.Repeat("n", 63), long, "capture-id")
	tag, err := name.NewTag(image, name.StrictValidation)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(tag.Repository.Name()), 255)
	assert.Contains(t, image, "/kernel-cache-aaaaaaaa")
	assert.Equal(t, image, KernelCacheTargetImage("image-registry.openshift-image-registry.svc:5000", strings.Repeat("n", 63), long, "capture-id"))
	assert.NotEqual(t, image, KernelCacheTargetImage("image-registry.openshift-image-registry.svc:5000", strings.Repeat("n", 63), long[:252]+"c", "capture-id"))
}

func TestKernelCacheGPUTargetImage(t *testing.T) {
	image := "registry.example:5000/test/kernel-cache-qwen:669889f77f"
	assert.Equal(t, image, KernelCacheGPUTargetImage(image, ""))
	assert.Equal(t, image+"-l4", KernelCacheGPUTargetImage(image, "NVIDIA L4"))
}
