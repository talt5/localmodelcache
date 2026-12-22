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

package types

import corev1 "k8s.io/api/core/v1"

// OCI model mode constants for OciModelMode field.
const (
	OciModelModeModelcar = "modelcar"
	OciModelModeNative   = "native"
	OciModelModeFetch    = "fetch"
)

type StorageInitializerConfig struct {
	Image                   string `json:"image"`
	CpuRequest              string `json:"cpuRequest"`
	CpuLimit                string `json:"cpuLimit"`
	CpuModelcar             string `json:"cpuModelcar"`
	MemoryRequest           string `json:"memoryRequest"`
	MemoryLimit             string `json:"memoryLimit"`
	CaBundleConfigMapName   string `json:"caBundleConfigMapName"`
	CaBundleVolumeMountPath string `json:"caBundleVolumeMountPath"`
	MemoryModelcar          string `json:"memoryModelcar"`
	EnableOciImageSource    bool   `json:"enableModelcar"`
	UidModelcar             *int64 `json:"uidModelcar"`
	// EnableOciModelSupport enables any OCI-backed model storage path.
	// Backcompat: EnableOciImageSource (enableModelcar) remains functional; this is the newer switch.
	EnableOciModelSupport bool `json:"enableOciModelSupport"`
	// OciModelMode selects the materialization strategy for oci:// and oci+native:// URIs.
	// Valid values: "modelcar" (default), "native", "fetch". Empty resolves to "modelcar".
	OciModelMode string `json:"ociModelMode"`
	// OciInsecureRegistry opts OCI pulls out of TLS verification (plain HTTP or
	// self-signed certs with no distributable CA bundle). It applies to LocalModelCache / LocalModelNamespaceCache
	// download or import Jobs only when the source URI is oci:// or oci+*. Defaults to
	// false (secure/verified HTTPS) -- this must be an explicit opt-in, never inferred
	// from the registry host. Wired via the LOCALMODELCACHE_OCI_INSECURE_REGISTRY env var.
	OciInsecureRegistry bool `json:"ociInsecureRegistry"`
	// AllowedPrivateHosts are the hosts of http:// and https:// sources, such as archives, git
	// repositories and Azure storage, that may have a private address: a host name,
	// "*.example.com" for every name below a domain, or "*" for every host. Downloads from any
	// other private host are refused, since whoever creates a cache could read internal services
	// with them. No entry allows the addresses of the node itself or of cloud metadata services.
	AllowedPrivateHosts []string `json:"allowedPrivateHosts"`
	// ModelVolumeSource overrides the default emptyDir volume used as the shared
	// model staging area between the storage-initializer init container and the
	// serving container. When nil, emptyDir is used. Any valid corev1.VolumeSource
	// that supports ReadWriteOnce (or better) may be specified — e.g. ephemeral,
	// persistentVolumeClaim, or hostPath.
	ModelVolumeSource *corev1.VolumeSource `json:"modelVolumeSource,omitempty"`
}
