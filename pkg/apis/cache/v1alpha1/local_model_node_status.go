/*
Copyright 2024 The KServe Authors.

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

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

type LocalModelNodeStatus struct {
	// Status of each local model
	ModelStatus map[string]ModelStatus `json:"modelStatus,omitempty"`
	// ModelUsage lists the model folders that Pods on the node use, or used while the model was on
	// the node. The node agent writes it, and the controller places and evicts models with it.
	// +optional
	// +listType=map
	// +listMapKey=storageKey
	ModelUsage []ModelUsage `json:"modelUsage,omitempty"`
	// UsageObservedTime is when the node agent last changed modelUsage, or started to report it. The
	// controller evicts nothing from a node while it is unset: an older node agent does not report
	// the Pods that use its models, and the node agent unsets it while it cannot tell which models
	// some Pods use, for example when it cannot read their claims.
	// +optional
	UsageObservedTime *metav1.Time `json:"usageObservedTime,omitempty"`
	// FoundModels lists the complete model folders on the node's disk that the spec does not list:
	// those that were there when the node agent first reported for this LocalModelNode, as after the
	// node registered again, and those that Pods on the node still use. The controller takes back
	// those of the caches of the node's groups. The node agent deletes the others ten minutes after
	// it found them, once no Pod uses them.
	// +optional
	// +listType=map
	// +listMapKey=storageKey
	FoundModels []FoundModel `json:"foundModels,omitempty"`
	// Conditions holds ModelDiskMounted while the settings require a mounted disk for the models. It is
	// False while the node agent's hostPath is a folder on the node's own disk, as after a reboot that
	// did not mount the disk. Nothing is downloaded to the node then, and the other fields tell what was
	// on the missing disk.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`
}

// FoundModel is a complete model folder on a node's disk that the spec of its LocalModelNode does not
// list.
type FoundModel struct {
	// StorageKey names the model folder.
	StorageKey string `json:"storageKey"`
	// FoundTime is when the node agent first reported the folder.
	FoundTime metav1.Time `json:"foundTime"`
}

// ModelUsage is how the Pods on a node use a model folder.
type ModelUsage struct {
	// StorageKey names the model folder.
	StorageKey string `json:"storageKey"`
	// Pods counts the Pods on the node that have not finished and mount the model, Pending ones
	// included.
	// +optional
	Pods int32 `json:"pods,omitempty"`
	// PendingPods counts those of them that have not started yet. A model that only such Pods use
	// may be held for a Pod that waits for room for another model it needs.
	// +optional
	PendingPods int32 `json:"pendingPods,omitempty"`
	// LastUsedTime is when the last Pod on the node that used the model stopped.
	// +optional
	LastUsedTime *metav1.Time `json:"lastUsedTime,omitempty"`
	// UseCount counts the times a Pod on the node started to use the model while no other did.
	// +optional
	UseCount int64 `json:"useCount,omitempty"`
}

// InUse reports whether a Pod on the node uses the model.
func (in *ModelUsage) InUse() bool {
	return in.Pods > 0
}

// ModelStatus enum
// +kubebuilder:validation:Enum="";ModelDownloadPending;ModelDownloading;ModelDownloaded;ModelDownloadError
type ModelStatus string

// ModelStatus Enum values
const (
	ModelDownloadPending ModelStatus = "ModelDownloadPending"
	ModelDownloading     ModelStatus = "ModelDownloading"
	ModelDownloaded      ModelStatus = "ModelDownloaded"
	ModelDownloadError   ModelStatus = "ModelDownloadError"
)
