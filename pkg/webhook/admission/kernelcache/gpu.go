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

package kernelcache

import (
	"context"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	corev1helpers "k8s.io/component-helpers/scheduling/corev1"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/cpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

// podGPUs is what is known about the GPU of a Pod before the scheduler picks a node. It only saves
// the Pod volumes and a capture that it cannot need: the linker decides on the node.
type podGPUs struct {
	request gpumodel.Request
	// models are the GPU models of the kernel cache nodes that the Pod can land on, and the CPU
	// models of those without an NVIDIA GPU. It is empty when none of these nodes is known.
	models []gpumodel.Target
	// nodes are the names of the kernel cache nodes that take the Pod as they are now, without
	// those that are cordoned or tainted against it. A cache that fails on another node harms no Pod.
	nodes map[string]bool
}

// canGet reports whether the Pod can land on a node where a cache made for the target loads.
func (g podGPUs) canGet(target gpumodel.Target) bool {
	if gpumodel.Profile(target.GPUModel) != g.request.MIGProfile {
		return false
	}
	return len(g.models) == 0 || slices.Contains(g.models, target)
}

// gpusOfPod finds the GPU models, and the CPU models of nodes without an NVIDIA GPU, that the Pod
// can land on from the nodes that the kernel cache agents report, the Pod's own node selector and
// affinity, and the GPUs that it requests. It changes nothing about where the Pod goes.
func (m *PodMutator) gpusOfPod(ctx context.Context, pod *corev1.Pod, runtime *corev1.Container) (podGPUs, error) {
	gpus := podGPUs{request: gpumodel.RequestOf(runtime), nodes: map[string]bool{}}
	kernelCacheNodes := &v1alpha1.KernelCacheNodeList{}
	if err := m.reader().List(ctx, kernelCacheNodes); err != nil {
		return gpus, err
	}
	// The manager caches the Nodes for its controllers.
	nodes := &corev1.NodeList{}
	if err := m.Client.List(ctx, nodes); err != nil {
		return gpus, err
	}
	nodesByName := make(map[string]*corev1.Node, len(nodes.Items))
	for index := range nodes.Items {
		nodesByName[nodes.Items[index].Name] = &nodes.Items[index]
	}

	affinity := nodeaffinity.GetRequiredNodeAffinity(pod)
	for index := range kernelCacheNodes.Items {
		kernelCacheNode := &kernelCacheNodes.Items[index]
		model, known := gpumodel.OfNode(kernelCacheNode.Status.GPUModels)
		if !known || (model == "" && gpus.request.NVIDIA) {
			continue
		}
		target := gpumodel.Target{GPUModel: gpumodel.WithProfile(model, gpus.request.MIGProfile)}
		if model == "" {
			// No cache loads on a node whose CPU model is unknown, and none is captured there.
			if target.CPUModel, known = cpumodel.OfNode(kernelCacheNode.Status.CPUModels); !known {
				continue
			}
		}
		if node := nodesByName[kernelCacheNode.Name]; node != nil {
			if fits, err := affinity.Match(node); err == nil && !fits {
				continue
			}
			if !offersGPUs(node, runtime) {
				continue
			}
			gpus.nodes[node.Name] = takesPod(node, pod)
		}
		if !slices.Contains(gpus.models, target) {
			gpus.models = append(gpus.models, target)
		}
	}
	slices.SortFunc(gpus.models, func(a, b gpumodel.Target) int {
		return strings.Compare(a.GPUModel+"\x00"+a.CPUModel, b.GPUModel+"\x00"+b.CPUModel)
	})
	return gpus, nil
}

// takesPod reports whether the scheduler can put a Pod on a node by the node's taints. A cordoned
// node has one too, and so has one that is not ready or whose disk is full.
func takesPod(node *corev1.Node, pod *corev1.Pod) bool {
	_, refused := corev1helpers.FindMatchingUntoleratedTaint(logger, node.Spec.Taints, pod.Spec.Tolerations, func(taint *corev1.Taint) bool {
		return taint.Effect == corev1.TaintEffectNoSchedule || taint.Effect == corev1.TaintEffectNoExecute
	}, true)
	return !refused && !node.Spec.Unschedulable
}

// offersGPUs reports whether a node has the NVIDIA resources that a container requests, such as
// MIG slices of one profile.
func offersGPUs(node *corev1.Node, runtime *corev1.Container) bool {
	for name, quantity := range runtime.Resources.Limits {
		if !strings.HasPrefix(string(name), gpumodel.ResourcePrefix) || quantity.IsZero() {
			continue
		}
		if offered := node.Status.Allocatable[name]; offered.IsZero() {
			return false
		}
	}
	return true
}
