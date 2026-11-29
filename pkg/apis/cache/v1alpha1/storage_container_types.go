/*
Copyright 2023 The KServe Authors.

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

package v1alpha1

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// StorageContainerSpec defines the container spec for the storage initializer init container, and the protocols it supports.
// +k8s:openapi-gen=true
type StorageContainerSpec struct {
	// Container spec for the storage initializer init container. For download Jobs, an empty image
	// means the configured download image, and empty resources the configured resources.
	Container corev1.Container `json:"container" validate:"required"`

	// List of URI formats that this container supports. The first one that matches is used.
	// +kubebuilder:validation:MaxItems=128
	SupportedUriFormats []SupportedUriFormat `json:"supportedUriFormats" validate:"required"`
	// WorkloadType must be localModelDownloadJob, the default, for the container to download
	// models. Nothing uses initContainer.
	// +kubebuilder:default="localModelDownloadJob"
	WorkloadType WorkloadType `json:"workloadType,omitempty"`

	// +kubebuilder:default=false
	SupportsMultiModelDownload *bool `json:"supportsMultiModelDownload,omitempty"`
}

// SupportedUriFormat matches source URIs by prefix or by regex, and sets how the download Job for
// a matching URI runs.
// +k8s:openapi-gen=true
// +kubebuilder:validation:XValidation:rule="has(self.prefix) != has(self.regex)",message="set exactly one of prefix and regex"
// +kubebuilder:validation:XValidation:rule="!has(self.targetPrefix) || has(self.prefix)",message="targetPrefix needs prefix"
// An invalid regex makes matches() fail, which rejects the object with the parse error. The rule
// is a raw string: gofmt would turn two single quotes in a doc comment into a typographic quote.
// +kubebuilder:validation:XValidation:rule=`!has(self.regex) || "".matches(self.regex) == "".matches(self.regex)`,message="regex must be a valid regular expression"
type SupportedUriFormat struct {
	// +kubebuilder:validation:MinLength=1
	Prefix string `json:"prefix,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	Regex string `json:"regex,omitempty"`

	// TargetPrefix replaces prefix in the URI that the container receives, so that a custom
	// prefix such as s5-cmd:// can stand for s3://. The model's folder is still keyed by the URI
	// the cache names.
	// +optional
	// +kubebuilder:validation:MinLength=1
	TargetPrefix string `json:"targetPrefix,omitempty"`

	// Env is added to the download container for matching URIs. A variable replaces one of the
	// same name from the container or from credentials.
	// +optional
	// +listType=map
	// +listMapKey=name
	Env []corev1.EnvVar `json:"env,omitempty"`

	// ServiceAccountName names a service account in the namespace of the download Job whose
	// Secrets give the credentials for matching URIs, when the cache names neither a
	// serviceAccountName nor a storage key. The Job does not run as this service account.
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`
}

// Matches reports whether the URI has this format.
func (f *SupportedUriFormat) Matches(uri string) (bool, error) {
	switch {
	case f.Prefix != "":
		return strings.HasPrefix(uri, f.Prefix), nil
	case f.Regex != "":
		return regexp.MatchString(f.Regex, uri)
	}
	return false, nil
}

// Resolve returns the URI that the container receives: with targetPrefix in place of prefix.
func (f *SupportedUriFormat) Resolve(uri string) string {
	if f.Prefix == "" || f.TargetPrefix == "" || !strings.HasPrefix(uri, f.Prefix) {
		return uri
	}
	return f.TargetPrefix + strings.TrimPrefix(uri, f.Prefix)
}

// +k8s:openapi-gen=true
type WorkloadType string

const (
	InitContainer         WorkloadType = "initContainer"
	LocalModelDownloadJob WorkloadType = "localModelDownloadJob"
)

// +k8s:openapi-gen=true
// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:resource:scope="Cluster"
type ClusterStorageContainer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec StorageContainerSpec `json:"spec,omitempty"`

	// +optional
	Disabled *bool `json:"disabled,omitempty"`
}

// +k8s:openapi-gen=true
// +kubebuilder:object:root=true
type ClusterStorageContainerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ClusterStorageContainer `json:"items" validate:"required"`
}

func (sc *ClusterStorageContainer) IsDisabled() bool {
	return sc.Disabled != nil && *sc.Disabled
}

func (spec *StorageContainerSpec) IsStorageUriSupported(storageUri string) (bool, error) {
	_, matched, err := spec.MatchUri(storageUri)
	return matched, err
}

// MatchUri returns the first supported URI format that matches the URI. A format with an invalid
// regex is skipped, so that it cannot hold up other URIs, and reported in the error, which can
// come with a match.
func (spec *StorageContainerSpec) MatchUri(uri string) (*SupportedUriFormat, bool, error) {
	var errs []error
	for i := range spec.SupportedUriFormats {
		format := &spec.SupportedUriFormats[i]
		matched, err := format.Matches(uri)
		if err != nil {
			errs = append(errs, fmt.Errorf("supportedUriFormats[%d]: %w", i, err))
			continue
		}
		if matched {
			return format, true, errors.Join(errs...)
		}
	}
	return nil, false, errors.Join(errs...)
}
