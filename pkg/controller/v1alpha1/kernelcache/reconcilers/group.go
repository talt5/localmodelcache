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

package reconcilers

import (
	"context"
	"reflect"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// leaderWorkerIndexLabel is 0 on the leaders of a LeaderWorkerSet, from their template.
const leaderWorkerIndexLabel = "leaderworkerset.sigs.k8s.io/worker-index"

// runtimeCompiled reports whether the runtime of a Pod compiled its kernels: it is ready. A worker
// of a multi-node group serves nothing and has no probe: its runtime runs, and its group's leader
// is ready, which it is only once every node of the group compiled. leader is the leader of a
// worker's group, nil when it is gone.
func runtimeCompiled(pod *corev1.Pod, worker bool, leader *corev1.Pod, containerName string) bool {
	if !worker {
		return runtimeReady(pod, containerName)
	}
	if leader == nil || !runtimeRunning(pod, containerName) {
		return false
	}
	name, err := kernelcacheutil.ResolveRuntimeContainerName(leader.Spec.Containers, leader.Annotations[constants.KernelCacheContainerAnnotationKey])
	return err == nil && runtimeReady(leader, name)
}

// groupLeader returns the leader of a worker's group, read from the API server, nil when the
// worker belongs to no LeaderWorkerSet any longer.
func groupLeader(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*corev1.Pod, error) {
	resolved, err := workload.Resolve(ctx, reader, pod)
	if err != nil || resolved == nil || resolved.Group == nil {
		return nil, client.IgnoreNotFound(err)
	}
	return resolved.Group.Leader, nil
}

func runtimeRunning(pod *corev1.Pod, containerName string) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == containerName {
			return status.State.Running != nil
		}
	}
	return false
}

// isGroupWorker reports whether the webhook recorded a Pod as a worker of a multi-node group.
func isGroupWorker(pod *corev1.Pod) bool {
	group, err := workload.RecordedGroup(pod)
	return err == nil && group != nil && group.WorkerIndex > 0
}

// isGroupLeader reports whether a Pod is the leader of a group of a LeaderWorkerSet.
func isGroupLeader(pod *corev1.Pod) bool {
	return pod.Labels[workload.LeaderWorkerSetNameLabel] != "" && pod.Labels[leaderWorkerIndexLabel] == "0"
}

// groupLeaderStatusChanged passes the updates of a leader's status: its workers wait for it to be
// ready.
func groupLeaderStatusChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(event.CreateEvent) bool { return false },
		UpdateFunc: func(e event.UpdateEvent) bool {
			pod, ok := e.ObjectNew.(*corev1.Pod)
			old, oldOK := e.ObjectOld.(*corev1.Pod)
			return ok && oldOK && isGroupLeader(pod) && !reflect.DeepEqual(old.Status, pod.Status)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// groupWorkerRequests maps a leader of a group to the other kernel cache Pods of its group, which
// the cache holds: they wait for the leader to be ready.
func groupWorkerRequests(ctx context.Context, reader client.Reader, object client.Object) []reconcile.Request {
	leader, ok := object.(*corev1.Pod)
	if !ok || !isGroupLeader(leader) {
		return nil
	}
	name, key := leader.Labels[workload.LeaderWorkerSetNameLabel], leader.Labels[workload.LeaderWorkerSetGroupKeyLabel]
	if key == "" {
		return nil
	}
	pods := &corev1.PodList{}
	if err := reader.List(ctx, pods, client.InNamespace(leader.Namespace), client.MatchingLabels{
		workload.LeaderWorkerSetNameLabel:     name,
		workload.LeaderWorkerSetGroupKeyLabel: key,
	}); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(pods.Items))
	for index := range pods.Items {
		if pods.Items[index].Name != leader.Name {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&pods.Items[index])})
		}
	}
	return requests
}
