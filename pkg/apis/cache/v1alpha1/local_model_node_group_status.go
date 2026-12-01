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
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type LocalModelNodeGroupStatus struct {
	// Used is the modelSize of the models on the nodes of this group, counting each source once.
	Used resource.Quantity `json:"used,omitempty"`
	// Available is storageLimit minus used, or zero when the group is over its limit.
	Available resource.Quantity `json:"available,omitempty"`
	// Models lists the models of the group's caches while its eviction policy is not None.
	// +optional
	// +listType=map
	// +listMapKey=storageKey
	Models []NodeGroupModel `json:"models,omitempty"`
}

// NodeGroupModel is the state of a model on the nodes of a group that evicts models. Caches with
// the same source share it.
type NodeGroupModel struct {
	// StorageKey names the folder of the model on the nodes.
	StorageKey string `json:"storageKey"`
	// SourceModelUri is the source of the model.
	SourceModelUri string `json:"sourceModelUri"`
	// Size is the largest modelSize among the caches of the model.
	Size resource.Quantity `json:"size"`
	// State is InUse or Idle while the model is on the nodes, Evicted once it was removed to make
	// room for another, and Pending while it waits for room.
	State NodeGroupModelState `json:"state"`
	// Pinned is true when a cache of the model has the label local.cache.ai/pinned=true. A pinned
	// model is never evicted.
	// +optional
	Pinned bool `json:"pinned,omitempty"`
	// LastUsedTime is when the last Pod that used the model stopped.
	// +optional
	LastUsedTime *metav1.Time `json:"lastUsedTime,omitempty"`
	// UseCount counts the times a Pod started to use the model while no other did.
	// +optional
	UseCount int64 `json:"useCount,omitempty"`
	// EvictionTime is when the model was evicted.
	// +optional
	EvictionTime *metav1.Time `json:"evictionTime,omitempty"`
}

// NodeGroupModelState is the state of a model on the nodes of a group.
// +kubebuilder:validation:Enum=InUse;Idle;Evicted;Pending
type NodeGroupModelState string

// NodeGroupModelState values.
const (
	// NodeGroupModelInUse means the model is on the nodes and a Pod that has not finished mounts it.
	// It is never evicted.
	NodeGroupModelInUse NodeGroupModelState = "InUse"
	// NodeGroupModelIdle means the model is on the nodes and no Pod uses it. The eviction policy
	// may evict it.
	NodeGroupModelIdle NodeGroupModelState = "Idle"
	// NodeGroupModelEvicted means the model was removed from the nodes to make room for another. It
	// comes back when a Pod mounts it, a new cache names it, or a cache of it is pinned.
	NodeGroupModelEvicted NodeGroupModelState = "Evicted"
	// NodeGroupModelPending means a new model waits for room.
	NodeGroupModelPending NodeGroupModelState = "Pending"
)

// Present reports whether the model is on the nodes.
func (state NodeGroupModelState) Present() bool {
	return state == NodeGroupModelInUse || state == NodeGroupModelIdle
}

// AbsentModels returns the storage keys of the models that the group keeps off its nodes, the
// Evicted and Pending ones. It is empty while the eviction policy is None.
func (in *LocalModelNodeGroup) AbsentModels() map[string]NodeGroupModelState {
	absent := map[string]NodeGroupModelState{}
	if !in.Spec.Evicts() {
		return absent
	}
	for i := range in.Status.Models {
		if model := &in.Status.Models[i]; !model.State.Present() {
			absent[model.StorageKey] = model.State
		}
	}
	return absent
}
