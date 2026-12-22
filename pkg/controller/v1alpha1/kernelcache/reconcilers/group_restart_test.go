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
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const groupCaptureName = "model-kcc-" + lwsTestRevision + "-w0-tesla-t4"

// succeededCapture is what a capture container reports after it pushed an image.
var succeededCapture = `{"state":"Succeeded","imageReference":"registry.example/team/kernel-cache-model@sha256:` + strings.Repeat("a", 64) + `"}`

// replaceLeader replaces the leader of the group with a new Pod of the same name, as LWS does when it
// restarts the group. The UID of the new Pod is model-0-again.
func (h *groupHarness) replaceLeader(t *testing.T, status corev1.PodStatus) {
	t.Helper()
	require.NoError(t, h.Delete(t.Context(), h.pod(t, "model-0")))
	require.NoError(t, h.clientset.CoreV1().Pods("team").Delete(t.Context(), "model-0", metav1.DeleteOptions{}))
	leader := h.groupPod(t, 0, status)
	leader.UID = "model-0-again"
	h.addPod(t, leader)
}

func (h *groupHarness) reconcileCaptures(t *testing.T) *v1alpha1.KernelCacheCapture {
	t.Helper()
	reconciler := &KernelCacheCaptureReconciler{Client: h.Client, Reader: h.Client}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)
	return h.capture(t, groupCaptureName)
}

// The Pods of a LeaderWorkerSet keep their names when their group restarts. The new leader is
// another Pod than the one whose capture failed, or that went while it captured, and captures again.
func TestRestartedGroupCapturesAgain(t *testing.T) {
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	for name, result := range map[string]string{
		"its producer went while it captured": "",
		"its capture failed":                  `{"state":"Failed","reason":"CaptureFailed","message":"the registry is down"}`,
		"its capture found no kernels":        `{"state":"Failed","reason":"NoKernels","message":"no compiled kernels found"}`,
		"its capture found nothing new":       `{"state":"Unchanged","message":"nothing new"}`,
	} {
		t.Run(name, func(t *testing.T) {
			harness := newGroupHarness(t)
			harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
			harness.reconcile(t, "model-0")
			first := harness.capture(t, groupCaptureName).Status.ActiveSession.ID
			if result != "" {
				harness.endCapture(t, "model-0", corev1.ContainerStateTerminated{Message: result})
				harness.reconcile(t, "model-0")
				require.True(t, isTerminalCapture(harness.reconcileCaptures(t)))
				// The same Pod does not capture twice.
				require.Equal(t, ctrl.Result{}, harness.reconcile(t, "model-0"))
				require.Equal(t, first, harness.capture(t, groupCaptureName).Status.ActiveSession.ID)
				harness.replaceLeader(t, readyStatus(t4))
			} else {
				require.NoError(t, harness.Delete(t.Context(), harness.pod(t, "model-0")))
				require.True(t, isTerminalCapture(harness.reconcileCaptures(t)))
				require.NoError(t, harness.clientset.CoreV1().Pods("team").Delete(t.Context(), "model-0", metav1.DeleteOptions{}))
				leader := harness.groupPod(t, 0, readyStatus(t4))
				leader.UID = "model-0-again"
				harness.addPod(t, leader)
			}

			harness.reconcile(t, "model-0")
			capture := harness.capture(t, groupCaptureName)
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, capture.Status.Phase)
			require.NotEqual(t, first, capture.Status.ActiveSession.ID)
			container, _ := harness.captureContainer(t, "model-0")
			require.NotNil(t, container, "the new leader captures")
		})
	}
}

// A group can restart while the controller does not run. The new leader does not carry on the
// session of the old one, whose capture container would start before its own runtime compiled.
func TestRestartedGroupDoesNotCarryOnASession(t *testing.T) {
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness := newGroupHarness(t)
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	harness.reconcile(t, "model-0")
	first := harness.capture(t, groupCaptureName).Status.ActiveSession.ID

	harness.replaceLeader(t, runningStatus(t4))
	harness.reconcile(t, "model-0")
	container, _ := harness.captureContainer(t, "model-0")
	require.Nil(t, container, "the runtime of the new leader is not ready")

	require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, harness.reconcileCaptures(t).Status.Phase, "its producer is gone")
	harness.updatePod(t, "model-0", func(pod *corev1.Pod) { pod.Status = readyStatus(t4) })
	harness.reconcile(t, "model-0")
	capture := harness.capture(t, groupCaptureName)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, capture.Status.Phase)
	require.NotEqual(t, first, capture.Status.ActiveSession.ID)
	container, _ = harness.captureContainer(t, "model-0")
	require.NotNil(t, container)
}

// The group restarts after a capture pushed its image, and before the controller completes it. The new
// leader is not the Pod that captured, so its spec says nothing about the image.
func TestCaptureOfAReplacedLeaderIsNotCompletedFromItsSuccessor(t *testing.T) {
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness := newGroupHarness(t)
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	harness.reconcile(t, "model-0")
	harness.endCapture(t, "model-0", corev1.ContainerStateTerminated{Message: succeededCapture})
	harness.reconcile(t, "model-0")
	harness.replaceLeader(t, readyStatus(t4))

	require.Equal(t, kernelCacheCaptureReasonProducerGone, failedCaptureReason(harness.reconcileCaptures(t)))
	harness.reconcile(t, "model-0")
	container, _ := harness.captureContainer(t, "model-0")
	require.NotNil(t, container, "the new leader captures")
}

// LWS deletes the leader of a group first, and the garbage collector its workers after it. A worker
// whose capture is not complete by then goes with its group, and the worker of the next one captures.
func TestCaptureOfAWorkerWhoseLeaderWent(t *testing.T) {
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	for name, restart := range map[string]func(*testing.T, *groupHarness){
		"the leader is gone": func(t *testing.T, harness *groupHarness) {
			require.NoError(t, harness.Delete(t.Context(), harness.pod(t, "model-0")))
		},
		"another leader has its name": func(t *testing.T, harness *groupHarness) {
			harness.replaceLeader(t, readyStatus(t4))
		},
		"the StatefulSet of the workers is gone": func(t *testing.T, harness *groupHarness) {
			require.NoError(t, harness.Delete(t.Context(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "model-0"}}))
		},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newGroupHarness(t)
			harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
			harness.addPod(t, harness.groupPod(t, 1, runningStatus(t4)))
			harness.reconcile(t, "model-0")
			harness.reconcile(t, "model-0-1")
			harness.endCapture(t, "model-0-1", corev1.ContainerStateTerminated{Message: succeededCapture})
			harness.reconcile(t, "model-0-1")
			restart(t, harness)

			harness.reconcileCaptures(t)
			capture := harness.capture(t, "model-kcc-"+lwsTestRevision+"-w1-tesla-t4")
			require.Equal(t, kernelCacheCaptureReasonProducerGone, failedCaptureReason(capture), capture.Status.Conditions)
			next := harness.groupPod(t, 1, runningStatus(t4))
			next.UID = "model-0-1-again"
			require.True(t, mayCapture(capture, next, false), "the worker of the next group captures")
		})
	}
}

// Only an error that says nothing about the capture is worth another try.
func TestIsReadFailure(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		want bool
	}{
		"no error":                  {},
		"what was read is wrong":    {err: errors.New("the capture is for Tesla T4, and its Pod ran on Tesla P4")},
		"the producer is gone":      {err: errCaptureProducerGone},
		"the API server is busy":    {err: fmt.Errorf("resolve: %w", apierrors.NewTooManyRequests("busy", 1)), want: true},
		"the network":               {err: fmt.Errorf("resolve: %w", &net.OpError{Op: "dial", Err: errors.New("connection refused")}), want: true},
		"the time is up":            {err: fmt.Errorf("resolve: %w", context.DeadlineExceeded), want: true},
		"the controller shuts down": {err: fmt.Errorf("resolve: %w", context.Canceled), want: true},
	} {
		require.Equal(t, test.want, isReadFailure(test.err), name)
	}
}

// The API server can fail while the controller completes a capture. The capture is not failed for
// good, since its image was pushed: the controller completes it once it can read the Pod's workload.
func TestCaptureCompletesAfterAFailedRead(t *testing.T) {
	image := "registry.example/team/cache@sha256:" + strings.Repeat("a", 64)
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	harness.endCapture(t, "pod", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"` + image + `"}`})
	harness.reconcile(t, "pod")

	failing := true
	reader := interceptor.NewClient(harness.Client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*appsv1.ReplicaSet); ok && failing {
				return apierrors.NewServerTimeout(schema.GroupResource{Group: "apps", Resource: "replicasets"}, "get", 1)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: reader}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}}
	_, err := reconciler.Reconcile(t.Context(), request)
	require.True(t, apierrors.IsServerTimeout(err), "the controller tries again: %v", err)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.Phase)

	failing = false
	_, err = reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.Phase)
}
