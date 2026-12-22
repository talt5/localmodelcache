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
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

func failedTestCapture(reason string) *v1alpha1.KernelCacheCapture {
	return &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "qwen-kcc-abc",
			Namespace: "team",
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"}},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "first-pod"},
			RuntimeResult: map[string]string{runtimeResultStateKey: runtimeResultFailedState, runtimeResultSourcePodNameKey: "first-pod"},
			Phase:         v1alpha1.KernelCacheCapturePhaseFailed,
			Conditions: []metav1.Condition{{
				Type:    kernelCacheCaptureReadyConditionType,
				Status:  metav1.ConditionFalse,
				Reason:  reason,
				Message: "push failed",
			}},
		},
	}
}

// A registry that is down fails one capture, and a runtime that had compiled nothing yet finds
// nothing, or no kernels. The next Pod of the revision captures again; one whose cache is too large
// would not.
func TestFailedCaptureReopensForTheNextPod(t *testing.T) {
	require.True(t, isReopenableCapture(failedTestCapture(kernelCacheCaptureReasonFailed)))
	require.True(t, isReopenableCapture(failedTestCapture(kernelCacheCaptureReasonProducerGone)))
	require.True(t, isReopenableCapture(failedTestCapture(kernelCacheCaptureReasonNoKernels)), "the runtime may not have compiled yet")
	require.False(t, isReopenableCapture(failedTestCapture(kernelCacheCaptureReasonTooLarge)), "the next Pod's cache is as large")
	manual := failedTestCapture(kernelCacheCaptureReasonFailed)
	manual.Labels = nil
	require.False(t, isReopenableCapture(manual))
	unchanged := failedTestCapture("")
	unchanged.Status.Phase, unchanged.Status.Conditions = v1alpha1.KernelCacheCapturePhaseUnchanged, nil
	require.True(t, isReopenableCapture(unchanged))
	unchanged.Labels = nil
	require.False(t, isReopenableCapture(unchanged), "the user decides about a capture of their own")
	require.Equal(t, "first-pod", failedCapturePod(failedTestCapture(kernelCacheCaptureReasonFailed)), "the Pod that failed does not capture again")

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := failedTestCapture(kernelCacheCaptureReasonFailed)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capture).WithStatusSubresource(capture).Build()
	first := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "first-pod", Namespace: "team"}}
	claimed, err := claimCapture(t.Context(), k8sClient, k8sClient, client.ObjectKeyFromObject(capture), first, nil)
	require.NoError(t, err)
	require.Nil(t, claimed, "the Pod that failed does not capture again")
	second := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "second-pod", Namespace: "team"}}
	claimed, err = claimCapture(t.Context(), k8sClient, k8sClient, client.ObjectKeyFromObject(capture), second, nil)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, claimed.Status.Phase)
	require.Equal(t, "second-pod", claimed.Status.ActiveSession.PodName)
	condition := meta.FindStatusCondition(claimed.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.Equal(t, kernelCacheCaptureReasonCapturing, condition.Reason)
	require.Equal(t, "capturing in Pod second-pod after the last attempt failed: push failed", condition.Message)
}

// A capture restored from a backup lost its owner. The controller adopts it instead of
// rejecting its Pods forever, and explains a capture that it cannot use.
func TestExistingCaptureFits(t *testing.T) {
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{Name: "qwen-abc", Namespace: "team", UID: "current"}}
	ownerRef := metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))
	stale := *ownerRef
	stale.UID = "restored"
	tests := []struct {
		name      string
		generated bool
		source    string
		owners    []metav1.OwnerReference
		want      bool
	}{
		{name: "owned", generated: true, source: "qwen", owners: []metav1.OwnerReference{*ownerRef}, want: true},
		{name: "generated without an owner", generated: true, source: "qwen", want: true},
		{name: "generated with a stale owner", generated: true, source: "qwen", owners: []metav1.OwnerReference{stale}, want: true},
		{name: "made by hand", source: "qwen"},
		{name: "another workload", generated: true, source: "other"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			capture := failedTestCapture(kernelCacheCaptureReasonFailed)
			capture.Status = v1alpha1.KernelCacheCaptureStatus{}
			capture.OwnerReferences = test.owners
			capture.Spec.SourceRef.Name = test.source
			if !test.generated {
				capture.Labels = nil
			}
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capture).Build()
			recorder := events.NewFakeRecorder(4)
			reconciler := &KernelCacheCaptureControllerReconciler{Client: k8sClient, Reader: k8sClient, Recorder: recorder}

			deployment := optedInDeployment("qwen", "team")
			resolved := &workload.Workload{Kind: workload.KindDeployment, Name: deployment.Name, UID: deployment.UID}
			fits, err := reconciler.existingCaptureFits(t.Context(), capture, deployment.Namespace, resolved, ownerRef)
			require.NoError(t, err)
			require.Equal(t, test.want, fits)
			current := &v1alpha1.KernelCacheCapture{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), current))
			if test.want {
				require.Equal(t, ownerRef.UID, metav1.GetControllerOf(current).UID)
				return
			}
			require.Contains(t, requireRecordedEvent(t, recorder.Events), "CaptureNotUsed")
		})
	}
}

// Deleting a KernelCache removes the cache. Its capture does not bring it back.
func TestDeletedKernelCacheStaysDeleted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	key := types.NamespacedName{Namespace: "team", Name: "cache"}
	capture := &v1alpha1.KernelCacheCapture{Status: v1alpha1.KernelCacheCaptureStatus{
		KernelCacheRef: &v1alpha1.NamespacedName{Namespace: key.Namespace, Name: key.Name},
	}}
	recorder := events.NewFakeRecorder(4)
	reconciler := &KernelCacheReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Recorder: recorder}

	deleted, err := reconciler.kernelCacheWasDeleted(t.Context(), capture, key)
	require.NoError(t, err)
	require.True(t, deleted)
	require.Contains(t, requireRecordedEvent(t, recorder.Events), "KernelCacheDeleted")

	unbound := &v1alpha1.KernelCacheCapture{}
	deleted, err = reconciler.kernelCacheWasDeleted(t.Context(), unbound, key)
	require.NoError(t, err)
	require.False(t, deleted, "a capture that never made the cache makes it")

	reconciler.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(&v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}).Build()
	deleted, err = reconciler.kernelCacheWasDeleted(t.Context(), capture, key)
	require.NoError(t, err)
	require.False(t, deleted)
}
