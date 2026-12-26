/*
Copyright 2021 The KServe Authors.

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
	"crypto/sha256"
	"fmt"
	"os"
	"strings"

	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

// LocalModelCache Constants
const (
	APIGroupName = "local.cache.ai"
)

var SystemNamespace = GetEnvOrDefault("POD_NAMESPACE", "localmodelcache")

// LocalModelConfigMapName is the ConfigMap, in SystemNamespace, that configures the
// local model cache and kernel cache controllers and their node agents.
var LocalModelConfigMapName = "localmodelcache-config"

// NodeAgentDaemonSetName is the DaemonSet, in SystemNamespace, of the node agent that downloads
// models.
const NodeAgentDaemonSetName = "localmodelcache-node-agent"

// Kernel cache annotations and labels
var (
	KernelCacheSupportedAnnotationKey        = APIGroupName + "/kernelcache-supported"
	KernelCacheSidecarInjectionAnnotationKey = APIGroupName + "/kernelcache-sidecar-injection"
	KernelCacheNodeGroupAnnotationKey        = APIGroupName + "/kernelcache-nodegroup"
	// KernelCacheModelURIAnnotationKey names the model a kernel-cache Pod serves. It is part of
	// the cache identity, so Pods that serve another model never share a cache.
	KernelCacheModelURIAnnotationKey = APIGroupName + "/kernelcache-model-uri"
	// KernelCacheContainerAnnotationKey names the runtime container of a kernel-cache Pod. It is
	// required when the Pod has more than one container.
	KernelCacheContainerAnnotationKey = APIGroupName + "/kernelcache-container"
	// KernelCacheWorkloadLabelKey is set by the kernel cache webhook to the name of the
	// workload, a Deployment or a LeaderWorkerSet, that owns an opted-in Pod. Controllers map
	// Pods to their workload through it.
	KernelCacheWorkloadLabelKey = APIGroupName + "/kernelcache-workload"
	// KernelCacheWorkloadAnnotationKey has the name when it is too long for the label, which then
	// holds its hash. Package workload reads and writes both.
	KernelCacheWorkloadAnnotationKey = "internal." + APIGroupName + "/kernelcache-workload"
	// KernelCacheGroupAnnotationKey is set by the kernel cache webhook on the Pods of a multi-node
	// group, such as a LeaderWorkerSet's, to their place in the group and the runtime hash of the
	// group's leader. Package workload reads and writes it.
	KernelCacheGroupAnnotationKey = "internal." + APIGroupName + "/kernelcache-group"
	// The claims that the controller signs with a captured image: what it was captured for. A
	// KernelCache that names the image passes its check only when its artifact says the same.
	KernelCacheGPUModelClaim               = APIGroupName + "/gpu-model"
	KernelCacheCPUModelClaim               = APIGroupName + "/cpu-model"
	KernelCacheCompatibilityFootprintClaim = APIGroupName + "/compatibility-footprint"
)

// Namespaces with this label get the claims of every LocalModelCache without a namespaceSelector.
const (
	ModelsNamespaceLabelKey   = APIGroupName + "/models"
	ModelsNamespaceLabelValue = "enabled"
)

// A cache with this label pins its model: it goes to every node of the cache's node groups, and no
// node evicts it.
const (
	PinnedLabelKey   = APIGroupName + "/pinned"
	PinnedLabelValue = "true"
)

// Internal annotations
var (
	InternalAnnotationsPrefix = "internal." + APIGroupName
	// LocalModelUIDLabelKey holds the UID of the cache a PersistentVolume or claim belongs to.
	LocalModelUIDLabelKey = InternalAnnotationsPrefix + "/localmodel-uid"
	// LocalModelAnnotationKey and LocalModelNamespaceAnnotationKey name that cache. Its namespace
	// is empty for a cluster-scoped LocalModelCache.
	LocalModelAnnotationKey                          = InternalAnnotationsPrefix + "/localmodel"
	LocalModelNamespaceAnnotationKey                 = InternalAnnotationsPrefix + "/localmodel-namespace"
	KernelCacheUsageAnnotationKey                    = InternalAnnotationsPrefix + "/kernelcache-usage"
	KernelCacheCaptureGeneratedLabelKey              = InternalAnnotationsPrefix + "/kernelcache-capture-generated"
	KernelCacheNodeGroupSelectionSourceAnnotationKey = InternalAnnotationsPrefix + "/kernelcache-nodegroup-selection-source"
)

// KernelCacheImageFinalizer holds a KernelCache that the controller captured, or a complete capture that
// has no KernelCache, until the controller deleted its image and signature from the registry, as
// kernelcache.registry.imagePolicy asks.
const KernelCacheImageFinalizer = APIGroupName + "/kernelcache-image-finalizer"

// StorageSpec Constants
var (
	DefaultStorageSpecSecret = "storage-config"
)

const (
	OciURIPrefix = "oci://"

	PvcSourceMountName = "localmodelcache-pvc-source"
)

// GPU Constants
const (
	NvidiaGPUResourceType          = "nvidia.com/gpu"
	NvidiaMigGPUResourceTypePrefix = "nvidia.com/mig"
	AmdGPUResourceType             = "amd.com/gpu"
	IntelGPUResourceType           = "intel.com/gpu"
	GaudiGPUResourceType           = "habana.ai/gaudi"
)

var DefaultGPUResourceTypeList = []string{
	NvidiaGPUResourceType,
	AmdGPUResourceType,
	IntelGPUResourceType,
	GaudiGPUResourceType,
}

// DefaultModelLocalMountPath is where models will be mounted by the storage-initializer
const DefaultModelLocalMountPath = "/mnt/models"

// DefaultCaBundleVolumeMountPath Default path to mount CA bundle configmap volume
const DefaultCaBundleVolumeMountPath = "/etc/ssl/custom-certs"

// Custom CA bundle configmap Environment Variables
const (
	CaBundleConfigMapNameEnvVarKey   = "CA_BUNDLE_CONFIGMAP_NAME"
	CaBundleVolumeMountPathEnvVarKey = "CA_BUNDLE_VOLUME_MOUNT_POINT"
	// AllowedPrivateHostsEnvVarKey gives the storage initializer the hosts of http(s) sources
	// that may have a private address, separated by commas.
	AllowedPrivateHostsEnvVarKey = "LOCALMODELCACHE_ALLOWED_PRIVATE_HOSTS"
)

func GetEnvOrDefault(key string, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

// KernelCacheGroupRevisionID returns the ID that names the captures of one place in a multi-node
// group, such as 6c8d9f5b7-w1: each node of a group compiles its own ranks.
func KernelCacheGroupRevisionID(revisionID string, workerIndex int32) string {
	if revisionID == "" {
		return ""
	}
	return fmt.Sprintf("%s-w%d", revisionID, workerIndex)
}

// KernelCacheCaptureRevisionName returns the deterministic generated capture
// name for a workload revision. The revision identifier is retained in full so
// Pods from the same ReplicaSet resolve the same KCC. Long source names are
// shortened with a digest to keep the result within the Kubernetes name limit. Each GPU model has
// a capture of its own; gpuModel is empty for one on nodes without an NVIDIA GPU.
func KernelCacheCaptureRevisionName(sourceName, revisionID, gpuModel string) string {
	const marker = "-kcc-"
	const maxNameLength = 63

	if sourceName == "" || revisionID == "" {
		return ""
	}
	suffix := marker + withGPU(revisionID, gpuModel)
	available := maxNameLength - len(suffix)
	if available <= 0 {
		return ""
	}
	if short := shortName(sourceName, available); short != "" {
		return short + suffix
	}
	return ""
}

// shortName returns the name, or its start and a digest of it when it is longer than the limit. It
// returns "" when the limit leaves no room for both.
func shortName(name string, limit int) string {
	if len(name) <= limit {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	digestText := fmt.Sprintf("-%x", digest[:6])
	keep := limit - len(digestText)
	if keep < 1 {
		return ""
	}
	return strings.TrimRight(name[:keep], "-.") + digestText
}

// KernelCacheUsageRefs returns the caches, as namespace/name, that the webhook mounted into a Pod
// with these annotations: one for each GPU model that the Pod could land on.
func KernelCacheUsageRefs(annotations map[string]string) []string {
	value := annotations[KernelCacheUsageAnnotationKey]
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

// KernelCacheTargetImage returns the OCI image reference for the captures of a revision. Clients
// refuse a registry and repository of more than 255 characters, so it shortens a long workload name.
func KernelCacheTargetImage(registry, namespace, workloadName, captureID string) string {
	const maxWorkloadNameLength = 63
	return fmt.Sprintf("%s/%s/kernel-cache-%s:%s", strings.TrimSuffix(registry, "/"), namespace, shortName(workloadName, maxWorkloadNameLength), captureID)
}

// KernelCacheGPUTargetImage returns the target image for one GPU model. Its tag names the model,
// so that the captures of two models do not take each other's tag.
func KernelCacheGPUTargetImage(targetImage, gpuModel string) string {
	return withGPU(targetImage, gpuModel)
}

func withGPU(name, gpuModel string) string {
	if slug := gpumodel.Slug(gpuModel); slug != "" {
		return name + "-" + slug
	}
	return name
}
