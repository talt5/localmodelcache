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

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type LocalModelCacheStatus struct {
	// State of the model on each node of its node groups, like ModelDownloaded, ModelOnDemand or
	// NodeNotReady.
	NodeStatus map[string]NodeStatus `json:"nodeStatus,omitempty"`

	// How many nodes have the model available locally
	// +optional
	ModelCopies *ModelCopies `json:"copies,omitempty"`
	// SubPath is the directory, relative to the root of the cache's volume, that holds the
	// model files: models/<storage key>. Mount it with volumeMounts[].subPath from a volume of
	// your own or from spec.pvcRef. The root of each claim that the controller creates already is
	// that directory, so a node-local LocalModelNamespaceCache with such claims leaves it empty.
	// +optional
	SubPath string `json:"subPath,omitempty"`
	// PersistentVolumeClaims lists the claims that expose the model to workloads. For a
	// LocalModelNamespaceCache they are in its namespace: <cache>-<node group> for each node
	// group, or spec.pvcRef in shared-PVC mode. For a LocalModelCache they are written as
	// <namespace>/<cache>-<node group>, for each namespace it selects.
	// +optional
	PersistentVolumeClaims []string `json:"persistentVolumeClaims,omitempty"`

	// Conditions describes the observed state of the cache. For shared-PVC mode
	// (LocalModelNamespaceCache with pvcRef) a positive-polarity Ready condition is the
	// stable readiness contract for the workloads that mount the claim.
	// +optional
	// +patchMergeKey=type
	// +patchStrategy=merge
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty" patchStrategy:"merge" patchMergeKey:"type"`

	// SharedPVCImport records the last successful shared-PVC import. It is set only for a
	// LocalModelNamespaceCache in shared-PVC mode and is the durable evidence that the
	// destination was published as Ready, so the controller does not start a new import
	// writer against data that active consumers still read once the retained Job is gone.
	// While it is present, a consumer already bound to the cache keeps its binding through
	// NotReady; it is cleared when the referenced claim is gone or a fresh import starts,
	// which releases bound consumers from a claim that holds no data they can use.
	// +optional
	SharedPVCImport *SharedPVCImportStatus `json:"sharedPVCImport,omitempty"`
}

// SharedPVCImportStatus describes a completed shared-PVC import.
type SharedPVCImportStatus struct {
	// PVCUID is the UID of the referenced PersistentVolumeClaim the model was imported onto.
	// A claim recreated under the same name has a different UID and is imported again.
	PVCUID types.UID `json:"pvcUID"`
	// CompletionTime is when the import Job completed.
	// +optional
	CompletionTime *metav1.Time `json:"completionTime,omitempty"`
}

// +k8s:openapi-gen=true
type NamespacedName struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
}

// NodeStatus is the state of a cache's model on one node of its node groups.
// +kubebuilder:validation:Enum="";NodeNotReady;ModelDownloadPending;ModelDownloading;ModelDownloaded;ModelDownloadError;ModelOnDemand;ModelDiskNotMounted
type NodeStatus string

// NodeStatus values. Apart from NodeNotReady, they describe the model, which is downloaded on the
// node.
const (
	// NodeNotReady means the node is not ready and the model is not known to be on it.
	NodeNotReady NodeStatus = "NodeNotReady"
	// NodeModelDownloadPending means the model must go to the node and its download has not started:
	// it waits for its Job, or for room on the node.
	NodeModelDownloadPending NodeStatus = "ModelDownloadPending"
	// NodeModelDownloading means the model is being downloaded to the node.
	NodeModelDownloading NodeStatus = "ModelDownloading"
	// NodeModelDownloaded means the model is on the node.
	NodeModelDownloaded NodeStatus = "ModelDownloaded"
	// NodeModelDownloadError means the download to the node failed.
	NodeModelDownloadError NodeStatus = "ModelDownloadError"
	// NodeModelOnDemand means the model is not on the node, and is downloaded there when a Pod on the
	// node mounts it. Only pinned models go to every node.
	NodeModelOnDemand NodeStatus = "ModelOnDemand"
	// NodeModelDiskNotMounted means the node needs the model or had it, and the disk of its models is not
	// mounted. Nothing is downloaded to the node until it is.
	NodeModelDiskNotMounted NodeStatus = "ModelDiskNotMounted"
)

type ModelCopies struct {
	Available int `json:"available,omitempty"`
	// Total number of nodes that hold the model or must download it, those that are not ready
	// included. Nodes where it is ModelOnDemand are not counted.
	Total int `json:"total,omitempty"`
	// Download Failed
	Failed int `json:"failed,omitempty"`
}
