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

package workload

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// LeaderWorkerSetGVK is the kind of a LeaderWorkerSet (sigs.k8s.io/lws). The controllers read it as
// unstructured: its Go types are a module of their own, and it may not be installed.
var LeaderWorkerSetGVK = schema.GroupVersionKind{Group: "leaderworkerset.x-k8s.io", Version: "v1", Kind: "LeaderWorkerSet"}

// The labels and annotations that the templates of a LeaderWorkerSet give its Pods. They are on a
// Pod when it is admitted, unlike the ones that the webhook of LWS adds.
const (
	// LeaderWorkerSetNameLabel names the LeaderWorkerSet of a Pod.
	LeaderWorkerSetNameLabel = "leaderworkerset.sigs.k8s.io/name"
	// LeaderWorkerSetRevisionLabel names the revision of the templates of a Pod.
	LeaderWorkerSetRevisionLabel = "leaderworkerset.sigs.k8s.io/template-revision-hash"
	// LeaderWorkerSetGroupKeyLabel is the same on the Pods of one group. The webhook of LWS sets it
	// on a leader, the template of its workers on them.
	LeaderWorkerSetGroupKeyLabel = "leaderworkerset.sigs.k8s.io/group-key"
	// leaderWorkerSetSizeAnnotation is the number of Pods of the group.
	leaderWorkerSetSizeAnnotation = "leaderworkerset.sigs.k8s.io/size"
)

const statefulSetKind = "StatefulSet"

// resolveStatefulSetPod resolves a Pod that a StatefulSet controls: the leader of a group, whose
// StatefulSet the LeaderWorkerSet controls, or a worker, whose StatefulSet its leader controls.
// Its index in the group is its ordinal: LWS numbers the workers of a group from 1.
func resolveStatefulSetPod(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*Workload, error) {
	statefulSet, err := controllingStatefulSet(ctx, reader, pod)
	if err != nil || statefulSet == nil {
		return nil, err
	}
	if owner := controllerOwner(statefulSet, LeaderWorkerSetGVK.GroupVersion().String(), LeaderWorkerSetGVK.Kind); owner != nil {
		return resolveLeader(ctx, reader, pod, owner)
	}
	leaderRef := controllerOwner(statefulSet, corev1.SchemeGroupVersion.String(), "Pod")
	if leaderRef == nil {
		return nil, nil
	}
	leader := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: statefulSet.Namespace, Name: leaderRef.Name}, leader); err != nil {
		return nil, err
	}
	if leader.UID != leaderRef.UID {
		return nil, nil
	}
	// The leader is never a worker itself, so resolving it ends.
	var resolved *Workload
	if controllerOwner(leader, appsv1.SchemeGroupVersion.String(), statefulSetKind) != nil {
		var leaderSet *appsv1.StatefulSet
		if leaderSet, err = controllingStatefulSet(ctx, reader, leader); err != nil || leaderSet == nil {
			return nil, err
		}
		if owner := controllerOwner(leaderSet, LeaderWorkerSetGVK.GroupVersion().String(), LeaderWorkerSetGVK.Kind); owner != nil {
			resolved, err = resolveLeader(ctx, reader, leader, owner)
		}
	} else {
		resolved, err = resolveReplicaSetPod(ctx, reader, leader)
	}
	if err != nil || resolved == nil || resolved.Kind != KindLeaderWorkerSet {
		return nil, err
	}

	size, err := podGroupSize(pod)
	if err != nil {
		return nil, err
	}
	if size == 0 {
		size = resolved.Group.Size
	} else if size != resolved.Group.Size {
		return nil, fmt.Errorf("the Pod is in a group of %d, and its leader %s in a group of %d", size, leader.Name, resolved.Group.Size)
	}
	index, err := workerIndex(pod, statefulSet)
	if err != nil {
		return nil, err
	}
	if index < 1 || index >= size {
		return nil, fmt.Errorf("the Pod is worker %d of a group of %d, whose workers are 1 to %d", index, size, size-1)
	}
	resolved.RevisionID = pod.Labels[LeaderWorkerSetRevisionLabel]
	resolved.Group = &Group{Size: size, WorkerIndex: index, Leader: leader}
	return resolved, nil
}

// resolveLeader resolves the leader of a group, which owner names its LeaderWorkerSet.
func resolveLeader(ctx context.Context, reader client.Reader, pod *corev1.Pod, owner *metav1.OwnerReference) (*Workload, error) {
	leaderWorkerSet := &unstructured.Unstructured{}
	leaderWorkerSet.SetGroupVersionKind(LeaderWorkerSetGVK)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: owner.Name}, leaderWorkerSet); err != nil {
		return nil, err
	}
	if leaderWorkerSet.GetUID() != owner.UID {
		return nil, nil
	}
	size, err := podGroupSize(pod)
	if err != nil {
		return nil, err
	}
	if size == 0 {
		// LWS defaults the size to 1.
		value, found, err := unstructured.NestedInt64(leaderWorkerSet.Object, "spec", "leaderWorkerTemplate", "size")
		switch {
		case err != nil:
			return nil, fmt.Errorf("read the size of LeaderWorkerSet %s: %w", leaderWorkerSet.GetName(), err)
		case !found:
			size = 1
		case value < 1 || value > maxGroupSize:
			return nil, fmt.Errorf("LeaderWorkerSet %s has a group size of %d", leaderWorkerSet.GetName(), value)
		default:
			size = int32(value) //nolint:gosec // between 1 and maxGroupSize
		}
	}
	return &Workload{
		Kind:         KindLeaderWorkerSet,
		Name:         leaderWorkerSet.GetName(),
		UID:          leaderWorkerSet.GetUID(),
		RevisionID:   pod.Labels[LeaderWorkerSetRevisionLabel],
		CaptureOwner: captureOwner(leaderWorkerSet, LeaderWorkerSetGVK),
		Group:        &Group{Size: size, WorkerIndex: 0},
	}, nil
}

// maxGroupSize bounds the size of a group, far above any group of nodes that serves one model.
const maxGroupSize = 1 << 16

// podGroupSize returns the size that the Pod's template gives its group, 0 when it gives none. It
// is the size of the Pod's own revision, which during a rollout can differ from the size that the
// LeaderWorkerSet has now.
func podGroupSize(pod *corev1.Pod) (int32, error) {
	value, found := pod.Annotations[leaderWorkerSetSizeAnnotation]
	if !found {
		return 0, nil
	}
	size, err := strconv.ParseInt(value, 10, 32)
	if err != nil || size < 1 || size > maxGroupSize {
		return 0, fmt.Errorf("the Pod's %s annotation is %q, not a group size", leaderWorkerSetSizeAnnotation, value)
	}
	return int32(size), nil
}

// workerIndex returns a worker's ordinal in its StatefulSet: the pod index label of the StatefulSet
// controller, or else the end of the Pod's name.
func workerIndex(pod *corev1.Pod, statefulSet *appsv1.StatefulSet) (int32, error) {
	value, found := pod.Labels[appsv1.PodIndexLabel]
	if !found {
		suffix, cut := strings.CutPrefix(pod.Name, statefulSet.Name+"-")
		if !cut {
			return 0, fmt.Errorf("the Pod %s is not named after its StatefulSet %s", pod.Name, statefulSet.Name)
		}
		value = suffix
	}
	index, err := strconv.ParseInt(value, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("the Pod %s has no ordinal in its StatefulSet: %q", pod.Name, value)
	}
	return int32(index), nil
}

// controllingStatefulSet returns the StatefulSet that controls the Pod, nil when there is none or
// it does not match the reference.
func controllingStatefulSet(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*appsv1.StatefulSet, error) {
	ref := controllerOwner(pod, appsv1.SchemeGroupVersion.String(), statefulSetKind)
	if ref == nil {
		return nil, nil
	}
	statefulSet := &appsv1.StatefulSet{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: ref.Name}, statefulSet); err != nil {
		return nil, err
	}
	if statefulSet.UID != ref.UID {
		return nil, nil
	}
	return statefulSet, nil
}
