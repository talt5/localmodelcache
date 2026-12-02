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
)

type LocalModelNodeGroupStatus struct {
	// Used is the modelSize of the group's models on its fullest node, counting each source once.
	// Models that are being downloaded count.
	Used resource.Quantity `json:"used,omitempty"`
	// Available is storageLimit minus used: the room left on every node of the group, or zero when a
	// node is over the limit.
	Available resource.Quantity `json:"available,omitempty"`
	// Nodes lists the space that the group's models take on each of its nodes.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []NodeGroupNode `json:"nodes,omitempty"`
}

// NodeGroupNode is the space that the models of a group take on one of its nodes.
type NodeGroupNode struct {
	// Name of the node.
	Name string `json:"name"`
	// Used is the modelSize of the group's models on the node, or being downloaded to it, counting
	// each source once.
	Used resource.Quantity `json:"used"`
}
