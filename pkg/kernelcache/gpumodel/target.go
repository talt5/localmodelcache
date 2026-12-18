/*
Copyright 2026 The LocalModelCache Authors.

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

package gpumodel

import "github.com/talt5/localmodelcache/pkg/kernelcache/cpumodel"

// Target is what a kernel cache or a capture is made for: a GPU model, or on a node without an
// NVIDIA GPU, a CPU model. Compiled GPU kernels run on their GPU model whatever the CPU next to it,
// and compiled CPU kernels only on their CPU model.
type Target struct {
	GPUModel string
	CPUModel string
}

// TargetOf returns what a cache or capture with these models is for.
func TargetOf(gpuModel, cpuModel string) Target {
	if gpuModel != "" {
		return Target{GPUModel: gpuModel}
	}
	return Target{CPUModel: cpuModel}
}

// Name is the model that the names of the target's captures and the tags of its images carry.
func (t Target) Name() string {
	if t.GPUModel != "" {
		return t.GPUModel
	}
	return t.CPUModel
}

// String describes the target in messages.
func (t Target) String() string {
	switch {
	case t.GPUModel != "":
		return t.GPUModel
	case t.CPUModel != "":
		return "the CPU " + t.CPUModel
	default:
		return "nodes without an NVIDIA GPU"
	}
}

// FitsNode reports whether a cache made for the target can be of use on a node with these GPU and
// CPU models.
func (t Target) FitsNode(nodeGPUModels, nodeCPUModels []string) bool {
	if t.GPUModel != "" {
		return FitsNode(t.GPUModel, nodeGPUModels)
	}
	nodeGPUModel, known := OfNode(nodeGPUModels)
	return known && nodeGPUModel == "" && cpumodel.FitsNode(t.CPUModel, nodeCPUModels)
}
