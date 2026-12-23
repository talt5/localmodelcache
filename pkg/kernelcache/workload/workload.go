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
	"cmp"
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/constants"
)

// The kinds of workloads whose Pods use kernel caches.
const (
	KindDeployment      = "Deployment"
	KindLeaderWorkerSet = "LeaderWorkerSet"
)

// Workload is the workload that owns a Pod, as the kernel cache sees it.
type Workload struct {
	Kind string
	Name string
	UID  types.UID
	// RevisionID names the revision of the Pod's template: the pod-template-hash of a
	// Deployment, the template-revision-hash of a LeaderWorkerSet. It is empty when the Pod has
	// none, and then the Pod does not capture.
	RevisionID string
	// CaptureOwner owns the captures of the revision, which go with it: the ReplicaSet of a
	// Deployment's revision, or the LeaderWorkerSet itself, which keeps no old revisions. It
	// never blocks the deletion of its owner, which would take a permission on the owner's
	// finalizers that the controller does not need.
	CaptureOwner metav1.OwnerReference
	// Group is the Pod's place in the group of a LeaderWorkerSet, nil for a Deployment.
	Group *Group
	// CreateFailure is why the API server refused the last Pod of the ReplicaSet that creates the
	// Pod, empty when it did not, or for a reason that no change of the Pod helps against.
	CreateFailure string
}

// Group is a Pod's place in the group of a LeaderWorkerSet: a leader and size-1 workers, which
// run one model together. vLLM gives each node its own ranks, and so its own compiled kernels.
type Group struct {
	// Size is the number of Pods of the group, the leader included.
	Size int32
	// WorkerIndex is the Pod's index in its group, 0 for the leader.
	WorkerIndex int32
	// Leader is the leader Pod of a worker's group, nil for the leader itself.
	Leader *corev1.Pod
}

// Resolve resolves the workload that controls a Pod: a Deployment through its ReplicaSet, or a
// LeaderWorkerSet through the StatefulSets and leader Pods of its groups. It follows controller
// references, and returns nil when one of them is missing or does not match the object that it
// names, or the Pod belongs to another kind of workload. It reads only what the Pod has when it
// is admitted: other webhooks, such as the one of LWS, may change it later.
func Resolve(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*Workload, error) {
	if reader == nil || pod == nil {
		return nil, nil
	}
	if controllerOwner(pod, appsv1.SchemeGroupVersion.String(), statefulSetKind) != nil {
		return resolveStatefulSetPod(ctx, reader, pod)
	}
	return resolveReplicaSetPod(ctx, reader, pod)
}

// resolveReplicaSetPod resolves a Pod of a Deployment, which can be the leader of a group of a
// LeaderWorkerSet whose groups have hash identities.
func resolveReplicaSetPod(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*Workload, error) {
	resolved, err := resolveDeploymentBackedWorkload(ctx, reader, pod)
	if err != nil || resolved == nil {
		return nil, err
	}
	if owner := controllerOwner(resolved.Source, LeaderWorkerSetGVK.GroupVersion().String(), LeaderWorkerSetGVK.Kind); owner != nil {
		leader, err := resolveLeader(ctx, reader, pod, owner)
		if leader != nil {
			leader.CreateFailure = createFailure(resolved.ReplicaSet)
		}
		return leader, err
	}
	podRevisionID := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	replicaSetRevisionID := resolved.ReplicaSet.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	if podRevisionID != "" && replicaSetRevisionID != "" && podRevisionID != replicaSetRevisionID {
		return nil, fmt.Errorf("pod revision %q does not match ReplicaSet revision %q", podRevisionID, replicaSetRevisionID)
	}
	return &Workload{
		Kind:         KindDeployment,
		Name:         resolved.Source.Name,
		UID:          resolved.Source.UID,
		RevisionID:   resolved.RevisionID,
		CaptureOwner: captureOwner(resolved.ReplicaSet, appsv1.SchemeGroupVersion.WithKind(replicaSetKind)),

		CreateFailure: createFailure(resolved.ReplicaSet),
	}, nil
}

// unrelatedRefusals are in the messages of the API server when it refuses a Pod whatever is in it: a
// used up quota, a service account that is missing, and the webhook of somebody else that is down.
var unrelatedRefusals = []string{"exceeded quota", "error looking up service account", "failed calling webhook"}

// createFailure returns why the API server refused the last Pod of a ReplicaSet. The ReplicaSet
// controller drops the condition with the first Pod that it can create.
func createFailure(replicaSet *appsv1.ReplicaSet) string {
	for _, condition := range replicaSet.Status.Conditions {
		if condition.Type != appsv1.ReplicaSetReplicaFailure || condition.Status != corev1.ConditionTrue || condition.Reason != "FailedCreate" {
			continue
		}
		for _, unrelated := range unrelatedRefusals {
			if strings.Contains(condition.Message, unrelated) {
				return ""
			}
		}
		return cmp.Or(condition.Message, condition.Reason)
	}
	return ""
}

// Object returns a reference to the workload in a namespace, for events about it.
func (w *Workload) Object(namespace string) client.Object {
	gvk := appsv1.SchemeGroupVersion.WithKind(KindDeployment)
	if w.Kind == KindLeaderWorkerSet {
		gvk = LeaderWorkerSetGVK
	}
	object := &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: w.Name, UID: w.UID}}
	object.SetGroupVersionKind(gvk)
	return object
}

// CaptureID names the captures of the workload's Pods of one revision and, in a multi-node group,
// of one place in the group: each node compiles its own ranks. It is empty without a revision.
func (w *Workload) CaptureID() string {
	if w.Group == nil {
		return w.RevisionID
	}
	return constants.KernelCacheGroupRevisionID(w.RevisionID, w.Group.WorkerIndex)
}

func captureOwner(owner metav1.Object, gvk schema.GroupVersionKind) metav1.OwnerReference {
	reference := metav1.NewControllerRef(owner, gvk)
	reference.BlockOwnerDeletion = ptr.To(false)
	return *reference
}
