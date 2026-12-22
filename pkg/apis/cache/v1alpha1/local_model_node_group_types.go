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
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LocalModelNodeGroupSpec defines a group of nodes for to download the model to.
// +k8s:openapi-gen=true
type LocalModelNodeGroupSpec struct {
	// Max storage size per node in this node group. The models on each node, counting each source
	// URI once, must fit in it. Pinned models go to every node, so a cache that would take them over
	// it is refused, as is a model that could never fit next to them. Any other model goes to a node
	// when a Pod there mounts it, and takes the room it needs by eviction, or waits for it.
	StorageLimit resource.Quantity `json:"storageLimit"`
	// Eviction makes room on a node for a model that a Pod there needs, or that is pinned, by
	// removing models that no Pod on the node uses and no cache pins. Its policy is LeastRecentlyUsed
	// by default.
	// +kubebuilder:default={}
	// +optional
	Eviction *LocalModelEviction `json:"eviction,omitempty"`
	// Used to create PersistentVolumes for download Jobs and for workloads. It must be a local or
	// hostPath volume. Workloads get a hostPath volume of the model's folder. The nodes that match
	// nodeAffinity are the nodes of the group, and the node agent runs on them.
	PersistentVolumeSpec corev1.PersistentVolumeSpec `json:"persistentVolumeSpec"`
	// Used to create PersistentVolumeClaims for download Jobs and for workloads.
	PersistentVolumeClaimSpec corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaimSpec"`
	// Tolerations let the node agent and the download Jobs run on the tainted nodes of the group.
	// They add to those of the other groups and of the chart's node agent settings. One that is not
	// valid is left out, with a Warning event on the group. The operators Gt and Lt are not supported.
	// +optional
	// +listType=atomic
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`
}

// LocalModelEviction decides which models leave a node of the group to make room for another.
// +k8s:openapi-gen=true
type LocalModelEviction struct {
	// Policy is the order in which the models that no Pod on the node uses and no cache pins are
	// evicted from it. None evicts nothing: a model then stays on a node until its cache is deleted.
	// +kubebuilder:default=LeastRecentlyUsed
	// +optional
	Policy EvictionPolicy `json:"policy,omitempty"`
}

// EvictionPolicy is the order in which a node group evicts models.
// +kubebuilder:validation:Enum=None;LeastRecentlyUsed;LeastFrequentlyUsed;OldestFirst;LargestFirst
type EvictionPolicy string

// EvictionPolicy values. A model is used on a node while a Pod on the node that has not finished
// mounts it. Each node counts its own uses.
const (
	// EvictionPolicyNone evicts nothing: a model stays on a node until its cache is deleted, and a
	// model that does not fit waits.
	EvictionPolicyNone EvictionPolicy = "None"
	// EvictionPolicyLeastRecentlyUsed evicts first the model whose last Pod on the node stopped
	// longest ago. A model that no Pod on the node used counts from the creation of its newest
	// cache.
	EvictionPolicyLeastRecentlyUsed EvictionPolicy = "LeastRecentlyUsed"
	// EvictionPolicyLeastFrequentlyUsed evicts first the model that Pods on the node started to use
	// the fewest times.
	EvictionPolicyLeastFrequentlyUsed EvictionPolicy = "LeastFrequentlyUsed"
	// EvictionPolicyOldestFirst evicts first the model whose newest cache was created first.
	EvictionPolicyOldestFirst EvictionPolicy = "OldestFirst"
	// EvictionPolicyLargestFirst evicts first the largest model, so that the fewest models go.
	EvictionPolicyLargestFirst EvictionPolicy = "LargestFirst"
)

// Evicts reports whether the policy evicts models to make room for others. A policy the API does
// not know, which the minimal CRDs do not refuse, evicts nothing.
func (policy EvictionPolicy) Evicts() bool {
	switch policy {
	case EvictionPolicyLeastRecentlyUsed, EvictionPolicyLeastFrequentlyUsed, EvictionPolicyOldestFirst, EvictionPolicyLargestFirst:
		return true
	}
	return false
}

// GetEvictionPolicy returns the eviction policy of the group. A group without one, as a client
// that does not apply the API defaults leaves it, has the default, LeastRecentlyUsed.
func (spec *LocalModelNodeGroupSpec) GetEvictionPolicy() EvictionPolicy {
	if spec.Eviction == nil || spec.Eviction.Policy == "" {
		return EvictionPolicyLeastRecentlyUsed
	}
	return spec.Eviction.Policy
}

// Evicts reports whether the group evicts models to make room for others.
func (spec *LocalModelNodeGroupSpec) Evicts() bool {
	return spec.GetEvictionPolicy().Evicts()
}

// +k8s:openapi-gen=true
// +genclient
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope="Cluster"
// +kubebuilder:printcolumn:name="Limit",type="string",JSONPath=".spec.storageLimit"
// +kubebuilder:printcolumn:name="Used",type="string",JSONPath=".status.used"
// +kubebuilder:printcolumn:name="Eviction",type="string",JSONPath=".spec.eviction.policy"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"
type LocalModelNodeGroup struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   LocalModelNodeGroupSpec   `json:"spec,omitempty"`
	Status LocalModelNodeGroupStatus `json:"status,omitempty"`
}

// +k8s:openapi-gen=true
// +kubebuilder:object:root=true
type LocalModelNodeGroupList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []LocalModelNodeGroup `json:"items"`
}
