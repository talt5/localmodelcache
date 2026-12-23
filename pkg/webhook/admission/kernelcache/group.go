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
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// errRayGroupWorker is why the workers of a Ray group of 3 or more nodes get no cache. Ray gives the
// leader's node the first ranks, and orders the other nodes by their random Ray node IDs: a worker
// gets other ranks, and so other kernels, at each start.
var errRayGroupWorker = errors.New("Ray gives the workers of a group of 3 or more nodes other ranks at each start; vLLM's own multi-node mode (--nnodes) has no such limit")

// groupRecord returns what the webhook records on a Pod of a multi-node group, nil for a Pod of a
// Deployment. The leader records the hash of its runtime from the Pod as it is admitted, before
// this webhook and the platform change it, as identities are. Its workers read it from the leader:
// with Ray, they compile what the leader's runtime tells them. An error means that the Pod cannot
// use kernel caches.
func groupRecord(pod *corev1.Pod, runtime *corev1.Container, resolved *workload.Workload, caches []kernelcacheutil.CacheFolder) (*workload.GroupRecord, error) {
	group := resolved.Group
	if group == nil {
		return nil, nil
	}
	record := &workload.GroupRecord{Size: group.Size, WorkerIndex: group.WorkerIndex}
	if group.Leader == nil {
		modelURI := strings.TrimSpace(pod.Annotations[constants.KernelCacheModelURIAnnotationKey])
		if cacheidentity.ModelURIHash(modelURI) == "" {
			return nil, fmt.Errorf("the Pod needs a valid %s annotation, which names the model that its caches are kept for", constants.KernelCacheModelURIAnnotationKey)
		}
		hash, err := cacheidentity.RuntimeHash(buildRuntimeIdentityFactors(pod, runtime, modelURI, caches))
		if err != nil {
			return nil, err
		}
		if hash == "" {
			return nil, fmt.Errorf("image %q names no version or digest, so no Pod could tell that a cache fits it; use a version tag or a digest", runtime.Image)
		}
		record.LeaderRuntimeHash = hash
		return record, nil
	}
	if group.Size >= 3 && runsRayWorker(runtime) {
		return nil, errRayGroupWorker
	}
	leaderRecord, err := workload.RecordedGroup(group.Leader)
	if err != nil {
		return nil, err
	}
	if leaderRecord == nil {
		return nil, fmt.Errorf("its leader %s does not use kernel caches: opt in both templates of the LeaderWorkerSet, and see the leader's warnings", group.Leader.Name)
	}
	record.LeaderRuntimeHash = leaderRecord.LeaderRuntimeHash
	return record, nil
}

// runsRayWorker reports whether a container runs a node of a Ray cluster without a server of its
// own, the way the vLLM docs start the workers of a LeaderWorkerSet: `ray start`, or vLLM's
// multi-node-serving.sh script. It reads the words of the command and its arguments, also those
// of a shell script.
func runsRayWorker(container *corev1.Container) bool {
	var words []string
	for _, value := range append(slices.Clone(container.Command), container.Args...) {
		for _, word := range strings.Fields(value) {
			words = append(words, strings.Trim(word, `"';&|()`))
		}
	}
	for index := 0; index+1 < len(words); index++ {
		switch path.Base(words[index]) {
		case "ray":
			if words[index+1] == "start" {
				return true
			}
		case "multi-node-serving.sh":
			if words[index+1] == "worker" {
				return true
			}
		}
	}
	return false
}

// leaderReadinessProblem returns why the workers of a group cannot capture. A worker serves
// nothing, so it captures once its leader is ready, after the whole group compiled its kernels:
// the leader's runtime needs a probe that tells.
func leaderReadinessProblem(resolved *workload.Workload) error {
	if resolved.Group == nil || resolved.Group.Leader == nil {
		return nil
	}
	leader := resolved.Group.Leader
	name, err := resolveRuntimeContainerName(leader, "")
	if err != nil {
		return fmt.Errorf("cannot tell the runtime container of its leader %s: %w", leader.Name, err)
	}
	container := &leader.Spec.Containers[findContainerIndex(leader.Spec.Containers, name)]
	if container.ReadinessProbe == nil && container.StartupProbe == nil {
		return fmt.Errorf("container %q of its leader %s needs a readinessProbe: the workers capture once the leader is ready, after the whole group compiled its kernels", container.Name, leader.Name)
	}
	return nil
}
