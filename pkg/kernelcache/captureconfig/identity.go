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

package captureconfig

import (
	"cmp"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
)

// Identity returns the identity of the cache that a capture with this runtime information takes
// from the runtime container of a workload's Pod. The controller gives it to the capture's
// artifact, and Pods find the cache by comparing theirs with it. group is the Pod's place in its
// multi-node group, nil for a Pod of a Deployment.
func (info RuntimeInfo) Identity(namespace, kind, name string, container *corev1.Container, group *v1alpha1.KernelCacheCaptureGroup) (v1alpha1.KernelCacheIdentity, error) {
	var groupFactors *cacheidentity.GroupFactors
	if group != nil {
		groupFactors = &cacheidentity.GroupFactors{
			Size:              group.Size,
			WorkerIndex:       group.WorkerIndex,
			LeaderRuntimeHash: info.LeaderRuntimeHash,
		}
	}
	return cacheidentity.Build(cacheidentity.KernelCacheIdentityFactors{
		Namespace:            namespace,
		WorkloadKind:         kind,
		WorkloadName:         name,
		RuntimeImage:         cmp.Or(info.RuntimeImage, container.Image), // Plans of 0.7.0 name no image.
		ModelURIHash:         info.ModelURIHash,
		CommandHash:          info.CommandHash,
		ArgsHash:             info.ArgsHash,
		RuntimeArgsHash:      info.RuntimeArgsHash,
		RuntimeEnvHash:       info.RuntimeEnvHash,
		RuntimeConfigFactors: cacheidentity.ExtractRuntimeConfigFactors(container),
		Group:                groupFactors,
	})
}
