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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// leaderWorkerSetFixture is a LeaderWorkerSet of size 2 as LWS builds it: the LeaderWorkerSet owns
// the leader StatefulSet, the leader Pod owns the StatefulSet of its group's workers.
type leaderWorkerSetFixture struct {
	scheme    *runtime.Scheme
	reader    client.Client
	lws       *unstructured.Unstructured
	leaderSet *appsv1.StatefulSet
	leader    *corev1.Pod
	workerSet *appsv1.StatefulSet
	worker    *corev1.Pod
	// extra are other objects of the cluster.
	extra []client.Object
}

func newLeaderWorkerSetFixture(t *testing.T) *leaderWorkerSetFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	lws := &unstructured.Unstructured{}
	lws.SetGroupVersionKind(LeaderWorkerSetGVK)
	lws.SetName("qwen")
	lws.SetNamespace("team")
	lws.SetUID("lws-uid")
	require.NoError(t, unstructured.SetNestedField(lws.Object, int64(2), "spec", "leaderWorkerTemplate", "size"))

	leaderSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen", Namespace: "team", UID: "leader-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(lws, LeaderWorkerSetGVK)},
	}}
	leader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen-0", Namespace: "team", UID: "leader-uid",
		Labels: map[string]string{
			LeaderWorkerSetNameLabel:                   "qwen",
			LeaderWorkerSetRevisionLabel:               "6c8d9f5b7",
			"leaderworkerset.sigs.k8s.io/worker-index": "0",
			appsv1.PodIndexLabel:                       "0",
		},
		Annotations:     map[string]string{leaderWorkerSetSizeAnnotation: "2"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leaderSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	workerSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen-0", Namespace: "team", UID: "worker-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leader, corev1.SchemeGroupVersion.WithKind("Pod"))},
	}}
	worker := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen-0-1", Namespace: "team", UID: "worker-uid",
		Labels: map[string]string{
			LeaderWorkerSetNameLabel:     "qwen",
			LeaderWorkerSetRevisionLabel: "6c8d9f5b7",
			LeaderWorkerSetGroupKeyLabel: "group-key",
			appsv1.PodIndexLabel:         "1",
		},
		Annotations: map[string]string{
			leaderWorkerSetSizeAnnotation:             "2",
			"leaderworkerset.sigs.k8s.io/leader-name": "qwen-0",
		},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(workerSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))},
	}}
	fixture := &leaderWorkerSetFixture{scheme: scheme, lws: lws, leaderSet: leaderSet, leader: leader, workerSet: workerSet, worker: worker}
	fixture.rebuildReader()
	return fixture
}

func (f *leaderWorkerSetFixture) rebuildReader(extra ...client.Object) {
	objects := append([]client.Object{f.lws, f.leaderSet, f.leader, f.workerSet}, f.extra...)
	f.reader = fake.NewClientBuilder().WithScheme(f.scheme).WithObjects(append(objects, extra...)...).Build()
}

func lwsCaptureOwner(lws *unstructured.Unstructured) metav1.OwnerReference {
	owner := metav1.NewControllerRef(lws, LeaderWorkerSetGVK)
	owner.BlockOwnerDeletion = ptr.To(false)
	return *owner
}

func TestResolveLeaderWorkerSetPods(t *testing.T) {
	fixture := newLeaderWorkerSetFixture(t)

	leader, err := Resolve(context.Background(), fixture.reader, fixture.leader)
	require.NoError(t, err)
	require.Equal(t, &Workload{
		Kind: KindLeaderWorkerSet, Name: "qwen", UID: "lws-uid", RevisionID: "6c8d9f5b7",
		CaptureOwner: lwsCaptureOwner(fixture.lws),
		Group:        &Group{Size: 2, WorkerIndex: 0},
	}, leader)

	require.Equal(t, "6c8d9f5b7-w0", leader.CaptureID())

	worker, err := Resolve(context.Background(), fixture.reader, fixture.worker)
	require.NoError(t, err)
	require.Equal(t, "6c8d9f5b7-w1", worker.CaptureID())
	require.Equal(t, KindLeaderWorkerSet, worker.Kind)
	require.Equal(t, "qwen", worker.Name)
	require.Equal(t, types.UID("lws-uid"), worker.UID)
	require.Equal(t, "6c8d9f5b7", worker.RevisionID)
	require.Equal(t, lwsCaptureOwner(fixture.lws), worker.CaptureOwner)
	require.Equal(t, int32(2), worker.Group.Size)
	require.Equal(t, int32(1), worker.Group.WorkerIndex)
	require.Equal(t, types.UID("leader-uid"), worker.Group.Leader.UID)
}

// The webhook of LWS, which sets the worker index label, may run after this one: the index comes
// from what the StatefulSet controller sets when it creates the Pod.
func TestResolveWorkerIndexWithoutTheLabelsOfLWS(t *testing.T) {
	for name, mutate := range map[string]func(*corev1.Pod){
		"from the pod index label": func(pod *corev1.Pod) {
			pod.Name = "unrelated-name"
			pod.Labels[appsv1.PodIndexLabel] = "3"
		},
		"from the name": func(pod *corev1.Pod) {
			pod.Name = "qwen-0-3"
			delete(pod.Labels, appsv1.PodIndexLabel)
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLeaderWorkerSetFixture(t)
			fixture.leader.Annotations[leaderWorkerSetSizeAnnotation] = "4"
			fixture.worker.Annotations[leaderWorkerSetSizeAnnotation] = "4"
			fixture.rebuildReader()
			mutate(fixture.worker)
			worker, err := Resolve(context.Background(), fixture.reader, fixture.worker)
			require.NoError(t, err)
			require.Equal(t, int32(3), worker.Group.WorkerIndex)
			require.Equal(t, int32(4), worker.Group.Size)
		})
	}
}

// With groupIdentity Hash, LWS runs the leaders from a Deployment that it controls.
func TestResolveLeaderWorkerSetWithHashIdentity(t *testing.T) {
	fixture := newLeaderWorkerSetFixture(t)
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen", Namespace: "team", UID: "leader-deployment-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(fixture.lws, LeaderWorkerSetGVK)},
	}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "qwen-5f4d", Namespace: "team", UID: "leader-replicaset-uid",
		Labels:          map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "5f4d"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	fixture.leader.Name = "qwen-5f4d-x7k2p"
	fixture.leader.Labels[appsv1.DefaultDeploymentUniqueLabelKey] = "5f4d"
	delete(fixture.leader.Labels, appsv1.PodIndexLabel)
	fixture.leader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
	fixture.workerSet.Name = fixture.leader.Name
	fixture.workerSet.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(fixture.leader, corev1.SchemeGroupVersion.WithKind("Pod"))}
	fixture.worker.Name = fixture.leader.Name + "-1"
	fixture.worker.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(fixture.workerSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	fixture.rebuildReader(deployment, replicaSet)

	leader, err := Resolve(context.Background(), fixture.reader, fixture.leader)
	require.NoError(t, err)
	require.Equal(t, KindLeaderWorkerSet, leader.Kind)
	require.Equal(t, "6c8d9f5b7", leader.RevisionID, "the revision of the LWS, not of its Deployment")
	require.Equal(t, &Group{Size: 2, WorkerIndex: 0}, leader.Group)

	worker, err := Resolve(context.Background(), fixture.reader, fixture.worker)
	require.NoError(t, err)
	require.Equal(t, KindLeaderWorkerSet, worker.Kind)
	require.Equal(t, int32(1), worker.Group.WorkerIndex)
	require.Equal(t, fixture.leader.Name, worker.Group.Leader.Name)
}

func TestResolveRejectsBrokenLeaderWorkerSetChains(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pod    func(*leaderWorkerSetFixture) *corev1.Pod
		mutate func(*leaderWorkerSetFixture)
	}{
		{
			name:   "leader StatefulSet UID mismatch",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.leader },
			mutate: func(f *leaderWorkerSetFixture) { f.leaderSet.UID = "other" },
		},
		{
			name:   "LeaderWorkerSet UID mismatch",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.leader },
			mutate: func(f *leaderWorkerSetFixture) { f.lws.SetUID("other") },
		},
		{
			name:   "LeaderWorkerSet UID mismatch seen from a worker",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) { f.lws.SetUID("other") },
		},
		{
			name:   "worker StatefulSet UID mismatch",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) { f.workerSet.UID = "other" },
		},
		{
			name:   "leader Pod UID mismatch",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) { f.leader.UID = "other" },
		},
		{
			name:   "a StatefulSet without a controller",
			pod:    func(f *leaderWorkerSetFixture) *corev1.Pod { return f.leader },
			mutate: func(f *leaderWorkerSetFixture) { f.leaderSet.OwnerReferences = nil },
		},
		{
			name: "a StatefulSet that another kind controls",
			pod:  func(f *leaderWorkerSetFixture) *corev1.Pod { return f.leader },
			mutate: func(f *leaderWorkerSetFixture) {
				f.leaderSet.OwnerReferences[0].APIVersion = "example.com/v1"
			},
		},
		{
			// A Pod's StatefulSet that another Pod controls makes no group unless that Pod is a
			// leader of a LeaderWorkerSet.
			name: "a worker whose leader is not a leader of a LeaderWorkerSet",
			pod:  func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) {
				f.leader.OwnerReferences = nil
			},
		},
		{
			// A Pod of a Deployment that no LeaderWorkerSet owns leads no group.
			name: "a worker whose leader belongs to a Deployment",
			pod:  func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) {
				deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "plain", Namespace: "team", UID: "deployment-uid"}}
				replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
					Name: "plain-7d9c", Namespace: "team", UID: "replicaset-uid",
					Labels:          map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "7d9c"},
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
				}}
				f.leader.Labels = map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "7d9c"}
				f.leader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))}
				f.extra = append(f.extra, deployment, replicaSet)
			},
		},
		{
			// Two Pods whose StatefulSets the other Pod controls would never end.
			name: "a leader that is itself a worker",
			pod:  func(f *leaderWorkerSetFixture) *corev1.Pod { return f.worker },
			mutate: func(f *leaderWorkerSetFixture) {
				f.leader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(f.workerSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newLeaderWorkerSetFixture(t)
			tc.mutate(fixture)
			fixture.rebuildReader()
			resolved, err := Resolve(context.Background(), fixture.reader, tc.pod(fixture))
			require.NoError(t, err)
			require.Nil(t, resolved)
		})
	}
}

func TestResolveRefusesWorkersOutsideTheirGroup(t *testing.T) {
	for name, mutate := range map[string]func(*leaderWorkerSetFixture){
		"index 0 for a worker":    func(f *leaderWorkerSetFixture) { f.worker.Labels[appsv1.PodIndexLabel] = "0" },
		"index past the group":    func(f *leaderWorkerSetFixture) { f.worker.Labels[appsv1.PodIndexLabel] = "2" },
		"index that is no number": func(f *leaderWorkerSetFixture) { f.worker.Labels[appsv1.PodIndexLabel] = "one" },
		"name of another set": func(f *leaderWorkerSetFixture) {
			delete(f.worker.Labels, appsv1.PodIndexLabel)
			f.worker.Name = "other-1"
		},
		"size that is no number":   func(f *leaderWorkerSetFixture) { f.worker.Annotations[leaderWorkerSetSizeAnnotation] = "two" },
		"size of zero":             func(f *leaderWorkerSetFixture) { f.worker.Annotations[leaderWorkerSetSizeAnnotation] = "0" },
		"leader with another size": func(f *leaderWorkerSetFixture) { f.leader.Annotations[leaderWorkerSetSizeAnnotation] = "3" },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newLeaderWorkerSetFixture(t)
			mutate(fixture)
			fixture.rebuildReader()
			resolved, err := Resolve(context.Background(), fixture.reader, fixture.worker)
			require.Error(t, err)
			require.Nil(t, resolved)
		})
	}
}

// The size annotation comes from the Pod's own template, which during a rollout can differ from
// the LeaderWorkerSet's current one. Without it the size of the LeaderWorkerSet counts.
func TestResolveGroupSize(t *testing.T) {
	fixture := newLeaderWorkerSetFixture(t)
	require.NoError(t, unstructured.SetNestedField(fixture.lws.Object, int64(4), "spec", "leaderWorkerTemplate", "size"))
	fixture.rebuildReader()
	leader, err := Resolve(context.Background(), fixture.reader, fixture.leader)
	require.NoError(t, err)
	require.Equal(t, int32(2), leader.Group.Size)

	delete(fixture.leader.Annotations, leaderWorkerSetSizeAnnotation)
	leader, err = Resolve(context.Background(), fixture.reader, fixture.leader)
	require.NoError(t, err)
	require.Equal(t, int32(4), leader.Group.Size)

	unstructured.RemoveNestedField(fixture.lws.Object, "spec", "leaderWorkerTemplate", "size")
	fixture.rebuildReader()
	leader, err = Resolve(context.Background(), fixture.reader, fixture.leader)
	require.NoError(t, err)
	require.Equal(t, int32(1), leader.Group.Size, "LWS defaults the size to 1")

	for _, size := range []int64{0, -1, maxGroupSize + 1} {
		require.NoError(t, unstructured.SetNestedField(fixture.lws.Object, size, "spec", "leaderWorkerTemplate", "size"))
		fixture.rebuildReader()
		_, err = Resolve(context.Background(), fixture.reader, fixture.leader)
		require.ErrorContains(t, err, "group size", "size %d", size)
	}
}

// A worker without the size of its group takes its leader's, and its revision is its own.
func TestResolveWorkerTakesWhatItLacksFromItsLeader(t *testing.T) {
	fixture := newLeaderWorkerSetFixture(t)
	delete(fixture.worker.Annotations, leaderWorkerSetSizeAnnotation)
	fixture.worker.Labels[LeaderWorkerSetRevisionLabel] = "worker-revision"
	worker, err := Resolve(context.Background(), fixture.reader, fixture.worker)
	require.NoError(t, err)
	require.Equal(t, int32(2), worker.Group.Size)
	require.Equal(t, int32(1), worker.Group.WorkerIndex)
	require.Equal(t, "worker-revision", worker.RevisionID)
}

func TestResolveReturnsReadErrors(t *testing.T) {
	fixture := newLeaderWorkerSetFixture(t)
	fixture.reader = fake.NewClientBuilder().WithScheme(fixture.scheme).WithObjects(fixture.leaderSet, fixture.workerSet).Build()

	_, err := Resolve(context.Background(), fixture.reader, fixture.leader)
	require.True(t, apierrors.IsNotFound(err), "the LeaderWorkerSet: %v", err)
	_, err = Resolve(context.Background(), fixture.reader, fixture.worker)
	require.True(t, apierrors.IsNotFound(err), "the leader Pod: %v", err)

	// A worker whose leader is there, but not its LeaderWorkerSet.
	fixture.reader = fake.NewClientBuilder().WithScheme(fixture.scheme).WithObjects(fixture.leaderSet, fixture.workerSet, fixture.leader).Build()
	_, err = Resolve(context.Background(), fixture.reader, fixture.worker)
	require.True(t, apierrors.IsNotFound(err), "the LeaderWorkerSet of the leader: %v", err)
}
