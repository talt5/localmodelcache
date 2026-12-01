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
	// Max storage size per node in this node group. A cache is refused when the modelSize of all
	// caches in the group, counting each source URI once, would exceed it, unless eviction can
	// make room for it.
	StorageLimit resource.Quantity `json:"storageLimit"`
	// Eviction makes room for a new model by removing models that no Pod uses from the nodes of the
	// group. Its policy is None by default: a cache that does not fit is refused.
	// +kubebuilder:default={}
	// +optional
	Eviction *LocalModelEviction `json:"eviction,omitempty"`
	// Used to create PersistentVolumes for download Jobs and for workloads. It must be a local or
	// hostPath volume. Workloads get a hostPath volume of the model's folder. The nodes that match
	// nodeAffinity are the nodes of the group.
	PersistentVolumeSpec corev1.PersistentVolumeSpec `json:"persistentVolumeSpec"`
	// Used to create PersistentVolumeClaims for download Jobs and for workloads.
	PersistentVolumeClaimSpec corev1.PersistentVolumeClaimSpec `json:"persistentVolumeClaimSpec"`
}

// LocalModelEviction decides which models leave the nodes of a group to make room for another.
// +k8s:openapi-gen=true
type LocalModelEviction struct {
	// Policy is the order in which the models that no Pod uses and no cache pins are evicted. None
	// evicts nothing.
	// +kubebuilder:default=None
	// +optional
	Policy EvictionPolicy `json:"policy,omitempty"`
}

// EvictionPolicy is the order in which a node group evicts models.
// +kubebuilder:validation:Enum=None;LeastRecentlyUsed;LeastFrequentlyUsed;OldestFirst;LargestFirst
type EvictionPolicy string

// EvictionPolicy values. A model is used while a Pod that has not finished mounts it.
const (
	// EvictionPolicyNone evicts nothing: a cache that does not fit is refused.
	EvictionPolicyNone EvictionPolicy = "None"
	// EvictionPolicyLeastRecentlyUsed evicts first the model whose last Pod stopped longest ago. A
	// model that no Pod used counts from the creation of its newest cache.
	EvictionPolicyLeastRecentlyUsed EvictionPolicy = "LeastRecentlyUsed"
	// EvictionPolicyLeastFrequentlyUsed evicts first the model that Pods started to use the fewest
	// times.
	EvictionPolicyLeastFrequentlyUsed EvictionPolicy = "LeastFrequentlyUsed"
	// EvictionPolicyOldestFirst evicts first the model whose newest cache was created first.
	EvictionPolicyOldestFirst EvictionPolicy = "OldestFirst"
	// EvictionPolicyLargestFirst evicts first the largest model, so that the fewest models go.
	EvictionPolicyLargestFirst EvictionPolicy = "LargestFirst"
)

// GetEvictionPolicy returns the eviction policy of the group. A group without one, as a client
// that does not apply the API defaults leaves it, has None.
func (spec *LocalModelNodeGroupSpec) GetEvictionPolicy() EvictionPolicy {
	if spec.Eviction == nil || spec.Eviction.Policy == "" {
		return EvictionPolicyNone
	}
	return spec.Eviction.Policy
}

// Evicts reports whether the group evicts models to make room for others. A policy the API does
// not know, which the minimal CRDs do not refuse, evicts nothing.
func (spec *LocalModelNodeGroupSpec) Evicts() bool {
	switch spec.GetEvictionPolicy() {
	case EvictionPolicyLeastRecentlyUsed, EvictionPolicyLeastFrequentlyUsed, EvictionPolicyOldestFirst, EvictionPolicyLargestFirst:
		return true
	}
	return false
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
