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

package localmodelnode

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func TestNextUsage(t *testing.T) {
	earlier := metav1.NewTime(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	now := metav1.NewTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	previous := []v1alpha1.ModelUsage{
		{StorageKey: "running", Pods: 1, UseCount: 3, LastUsedTime: &earlier},
		{StorageKey: "stopping", Pods: 2, UseCount: 1},
		{StorageKey: "idle", UseCount: 2, LastUsedTime: &earlier},
		{StorageKey: "gone", UseCount: 5, LastUsedTime: &earlier},
		{StorageKey: "gone-while-used", Pods: 1, UseCount: 1},
		{StorageKey: "idle-before", UseCount: 4, LastUsedTime: &earlier},
	}
	pods := map[string]int32{"running": 2, "starting": 1, "idle-before": 1, "elsewhere": 1}
	onNode := sets.New("running", "stopping", "idle", "starting", "idle-before")

	require.Equal(t, []v1alpha1.ModelUsage{
		// A model that is off the node is reported while Pods use it, so that it comes back.
		{StorageKey: "elsewhere", Pods: 1, UseCount: 1},
		{StorageKey: "idle", UseCount: 2, LastUsedTime: &earlier},
		{StorageKey: "idle-before", Pods: 1, UseCount: 5, LastUsedTime: &earlier},
		{StorageKey: "running", Pods: 2, UseCount: 3, LastUsedTime: &earlier},
		{StorageKey: "starting", Pods: 1, UseCount: 1},
		{StorageKey: "stopping", UseCount: 1, LastUsedTime: &now},
	}, nextUsage(previous, pods, onNode, now))
	require.Empty(t, nextUsage(nil, nil, onNode, now))
}

func TestStripPod(t *testing.T) {
	deleted := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vllm", Namespace: "team", UID: "uid", ResourceVersion: "7", DeletionTimestamp: &deleted,
			Labels: map[string]string{"app": "vllm"}, Annotations: map[string]string{"big": "value"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "worker",
			Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai"}},
			Volumes: []corev1.Volume{
				{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "qwen3-gpu", ReadOnly: true}}},
				{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Message: "waiting"},
	}
	stripped, err := StripPod(pod)
	require.NoError(t, err)
	require.Equal(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "vllm", Namespace: "team", UID: "uid", ResourceVersion: "7", DeletionTimestamp: &deleted},
		Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{
			{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "qwen3-gpu", ReadOnly: true}}},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}, stripped)

	other, err := StripPod("not a Pod")
	require.NoError(t, err)
	require.Equal(t, "not a Pod", other)
}

func TestPodUseChangedPredicate(t *testing.T) {
	pod := func(phase corev1.PodPhase, claims bool) *corev1.Pod {
		pod := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "worker"}, Status: corev1.PodStatus{Phase: phase}}
		if claims {
			pod.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
		}
		return pod
	}
	predicate := podUseChangedPredicate()
	require.True(t, predicate.Create(event.CreateEvent{Object: pod(corev1.PodPending, true)}))
	require.False(t, predicate.Create(event.CreateEvent{Object: pod(corev1.PodPending, false)}), "a Pod without claims uses no model")
	require.True(t, predicate.Delete(event.DeleteEvent{Object: pod(corev1.PodRunning, true)}))
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: pod(corev1.PodRunning, true), ObjectNew: pod(corev1.PodSucceeded, true)}))
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: pod(corev1.PodPending, true), ObjectNew: pod(corev1.PodRunning, true)}),
		"a Pod that starts uses its models already")
	require.False(t, predicate.Generic(event.GenericEvent{Object: pod(corev1.PodPending, true)}))
}
