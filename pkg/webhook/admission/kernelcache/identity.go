/*
Copyright 2026 The KServe Authors.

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
	"errors"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

type workloadRef struct {
	Kind string
	Name string
	// Group is the Pod's place in its multi-node group, nil for a Pod of a Deployment.
	Group *workload.GroupRecord
}

// identityForPod builds the KernelCache identity from the Pod workload, runtime container, model URI, and
// the caches that the webhook points into the cache path.
func identityForPod(pod *corev1.Pod, modelURI string, caches []kernelcacheutil.CacheFolder) (v1alpha1.KernelCacheIdentity, error) {
	source, err := workloadRefForPod(pod)
	if err != nil {
		return v1alpha1.KernelCacheIdentity{}, err
	}

	container, err := runtimeContainerForPod(pod)
	if err != nil {
		return v1alpha1.KernelCacheIdentity{}, err
	}

	identityFactors := buildRuntimeIdentityFactors(pod, container, modelURI, caches)
	identityFactors.Namespace = pod.Namespace
	identityFactors.WorkloadKind = source.Kind
	identityFactors.WorkloadName = source.Name
	if group := source.Group; group != nil {
		identityFactors.Group = &cacheidentity.GroupFactors{
			Size:              group.Size,
			WorkerIndex:       group.WorkerIndex,
			LeaderRuntimeHash: group.LeaderRuntimeHash,
		}
	}
	return cacheidentity.Build(identityFactors)
}

// workloadRefForPod reads the workload that the webhook resolved for the Pod and recorded on it:
// a LeaderWorkerSet when it recorded the Pod's group, or else a Deployment.
func workloadRefForPod(pod *corev1.Pod) (workloadRef, error) {
	name := workload.RecordedName(pod)
	if name == "" {
		return workloadRef{}, errors.New("workload identity label is required")
	}
	group, err := workload.RecordedGroup(pod)
	if err != nil {
		return workloadRef{}, err
	}
	if group != nil {
		return workloadRef{Kind: workload.KindLeaderWorkerSet, Name: name, Group: group}, nil
	}
	return workloadRef{Kind: workload.KindDeployment, Name: name}, nil
}

// captureIDForPod names the captures of the Pod: its revision and, in a multi-node group, its place
// there. It is empty for a Pod without a revision, which does not capture. The controller names
// the captures that it creates the same way, from the Pod's workload.
func captureIDForPod(pod *corev1.Pod, source workloadRef) string {
	if source.Group == nil {
		return pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	}
	return constants.KernelCacheGroupRevisionID(pod.Labels[workload.LeaderWorkerSetRevisionLabel], source.Group.WorkerIndex)
}

// resolveRuntimeContainerName resolves the requested container, or else the container the
// kernelcache-container annotation names, or else the Pod's only runtime container.
func resolveRuntimeContainerName(pod *corev1.Pod, requested string) (string, error) {
	if requested == "" {
		requested = pod.Annotations[constants.KernelCacheContainerAnnotationKey]
	}
	return kernelcacheutil.ResolveRuntimeContainerName(pod.Spec.Containers, requested)
}

// runtimeContainerForPod finds the Pod's runtime container.
func runtimeContainerForPod(pod *corev1.Pod) (*corev1.Container, error) {
	name, err := resolveRuntimeContainerName(pod, "")
	if err != nil {
		return nil, err
	}
	return &pod.Spec.Containers[findContainerIndex(pod.Spec.Containers, name)], nil
}

// buildRuntimeIdentityFactors builds runtime identity factors from a container and model URI.
// They come from the Pod as it is admitted, before this webhook and the platform change it, for
// the Pods that capture as for the ones that use caches.
func buildRuntimeIdentityFactors(pod *corev1.Pod, container *corev1.Container, modelURI string, caches []kernelcacheutil.CacheFolder) cacheidentity.KernelCacheIdentityFactors {
	runtimeConfigFactors := cacheidentity.ExtractRuntimeConfigFactors(container)
	identityFactors := cacheidentity.KernelCacheIdentityFactors{
		RuntimeImage:         container.Image,
		ModelURIHash:         cacheidentity.ModelURIHash(modelURI),
		RuntimeArgsHash:      cacheidentity.RuntimeArgsHash(container),
		RuntimeEnvHash:       cacheidentity.RuntimeEnvHash(pod, container, caches),
		RuntimeConfigFactors: runtimeConfigFactors,
	}
	if len(container.Command) > 0 {
		identityFactors.CommandHash = cacheidentity.HashStrings(container.Command)
	}
	if len(container.Args) > 0 {
		identityFactors.ArgsHash = cacheidentity.HashStrings(container.Args)
	}
	return identityFactors
}
