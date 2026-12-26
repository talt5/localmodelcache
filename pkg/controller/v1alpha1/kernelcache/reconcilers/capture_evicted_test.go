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
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const t4CaptureName = "model-kcc-669889f77f-tesla-t4"

// The copies of a capture count in the ephemeral storage of the Pod that serves. When the kubelet
// evicts it for them, the next Pod of the revision must not capture: it would be evicted as well.
func TestCaptureThatEvictsItsPodIsNotTriedAgain(t *testing.T) {
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	evictedAt := metav1.NewTime(time.Now().Truncate(time.Second))
	killed := func(at metav1.Time) corev1.ContainerStateTerminated {
		return corev1.ContainerStateTerminated{ExitCode: 137, Reason: "Error", FinishedAt: at}
	}
	const why = "Pod ephemeral local storage usage exceeds the total limit of containers 10Gi. "
	evict := func(t *testing.T, harness *captureHarness) {
		harness.updatePod(t, "first", func(pod *corev1.Pod) {
			pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "Evicted"
			pod.Status.Message = why
			pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
				Type: corev1.DisruptionTarget, Status: corev1.ConditionTrue, Reason: "TerminationByKubelet", LastTransitionTime: evictedAt,
			})
		})
	}
	event := func(t *testing.T, harness *captureHarness, reason, component string) {
		pod := harness.pod(t, "first")
		require.NoError(t, harness.Create(t.Context(), &corev1.Event{
			ObjectMeta:     metav1.ObjectMeta{Name: "first.18", Namespace: "team"},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Namespace: "team", Name: "first", UID: pod.UID},
			Reason:         reason, Message: why, Source: corev1.EventSource{Component: component}, LastTimestamp: evictedAt,
		}))
	}
	succeed := func(t *testing.T, harness *captureHarness) {
		harness.updatePod(t, "first", func(pod *corev1.Pod) { pod.Status.Phase = corev1.PodSucceeded })
	}
	for title, test := range map[string]struct {
		end  func(*testing.T, *captureHarness)
		want string
	}{
		"evicted at once": {end: evict, want: kernelcacheutil.KernelCacheCaptureReasonProducerEvicted},
		"the capture container ends before the Pod": {end: func(t *testing.T, harness *captureHarness) {
			harness.endCapture(t, "first", killed(metav1.NewTime(evictedAt.Add(2*time.Second))))
			harness.reconcile(t, "first")
			reconcileT4Capture(t, harness, nil)
			require.Equal(t, kernelCacheCaptureReasonFailed, failedCaptureReason(harness.capture(t, t4CaptureName)))
			evict(t, harness)
		}, want: kernelcacheutil.KernelCacheCaptureReasonProducerEvicted},
		"evicted long after its capture failed": {end: func(t *testing.T, harness *captureHarness) {
			harness.endCapture(t, "first", killed(metav1.NewTime(evictedAt.Add(-time.Minute))))
			harness.reconcile(t, "first")
			reconcileT4Capture(t, harness, nil)
			evict(t, harness)
		}, want: kernelCacheCaptureReasonFailed},
		"the runtime ends well when it is told to stop": {end: func(t *testing.T, harness *captureHarness) {
			event(t, harness, "Evicted", "kubelet")
			harness.endCapture(t, "first", killed(metav1.NewTime(evictedAt.Add(9*time.Second))))
			succeed(t, harness)
		}, want: kernelcacheutil.KernelCacheCaptureReasonProducerEvicted},
		"the runtime has not ended yet": {end: func(t *testing.T, harness *captureHarness) {
			event(t, harness, "Evicted", "kubelet")
			harness.endCapture(t, "first", killed(evictedAt))
			harness.reconcile(t, "first")
		}, want: kernelcacheutil.KernelCacheCaptureReasonProducerEvicted},
		"evicted by the event long after its capture failed": {end: func(t *testing.T, harness *captureHarness) {
			event(t, harness, "Evicted", "kubelet")
			harness.endCapture(t, "first", killed(metav1.NewTime(evictedAt.Add(-time.Minute))))
			harness.reconcile(t, "first")
		}, want: kernelCacheCaptureReasonFailed},
		"stopped by something else that calls it an eviction": {end: func(t *testing.T, harness *captureHarness) {
			event(t, harness, "Evicted", "descheduler")
			succeed(t, harness)
		}, want: kernelCacheCaptureReasonProducerGone},
		"failed for another reason": {end: func(t *testing.T, harness *captureHarness) {
			event(t, harness, "Killing", "kubelet")
			harness.updatePod(t, "first", func(pod *corev1.Pod) { pod.Status.Phase, pod.Status.Reason = corev1.PodFailed, "NodeShutdown" })
		}, want: kernelCacheCaptureReasonProducerGone},
	} {
		t.Run(title, func(t *testing.T) {
			harness := newCaptureHarness(t)
			harness.reconcilePod(t, "first", readyStatus(t4))
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, harness.capture(t, t4CaptureName).Status.Phase)

			test.end(t, harness)
			recorder := events.NewFakeRecorder(4)
			capture := reconcileT4Capture(t, harness, recorder)
			require.Equal(t, test.want, failedCaptureReason(capture))
			final := test.want == kernelcacheutil.KernelCacheCaptureReasonProducerEvicted
			if final {
				require.Contains(t, capture.Status.Conditions[0].Message, "exceeds the total limit of containers 10Gi")
				require.Equal(t, capture.Status, reconcileT4Capture(t, harness, recorder).Status, "it stays")
				event := requireRecordedEvent(t, recorder.Events)
				require.Contains(t, event, "Warning KernelCacheCaptureFailed KernelCacheCapture "+t4CaptureName+" failed, and no other Pod captures")
				require.Contains(t, event, "exceeds the total limit of containers 10Gi")
			}
			require.Empty(t, recorder.Events, "one event for an eviction, and none otherwise")

			harness.reconcilePod(t, "second", readyStatus(t4))
			container, _ := harness.captureContainer(t, "second")
			require.Equal(t, final, container == nil, "only a capture that did no harm is tried again")
		})
	}
}

func reconcileT4Capture(t *testing.T, harness *captureHarness, recorder events.EventRecorder) *v1alpha1.KernelCacheCapture {
	t.Helper()
	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client, Recorder: recorder}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)
	return harness.capture(t, t4CaptureName)
}
