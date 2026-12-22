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

package reconcilers

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
)

// isReopenableProducerGoneCapture identifies generated captures that can retry
// after their producer Pod disappeared before capture completion.
func isReopenableProducerGoneCapture(capture *v1alpha1.KernelCacheCapture) bool {
	if capture == nil || capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
		return false
	}
	if capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed ||
		capture.Status.Artifact != nil || capture.Status.KernelCacheRef != nil {
		return false
	}
	return failedCaptureReason(capture) == kernelCacheCaptureReasonProducerGone
}

// isReopenableCapture identifies generated captures that another Pod of their revision captures
// again: their producer disappeared, their capture failed, such as when the registry was down
// while it pushed, or it found nothing new, such as in a runtime that had not compiled yet.
func isReopenableCapture(capture *v1alpha1.KernelCacheCapture) bool {
	return unchangedCapture(capture) || kernelcacheutil.CaptureCanRetry(failedCaptureReason(capture))
}

// unchangedCapture identifies a generated capture whose last session found nothing new.
func unchangedCapture(capture *v1alpha1.KernelCacheCapture) bool {
	return capture != nil && capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true" &&
		capture.Status.Phase == v1alpha1.KernelCacheCapturePhaseUnchanged &&
		capture.Status.Artifact == nil && capture.Status.KernelCacheRef == nil
}

// failedCaptureReason returns the reason of a generated capture that failed without an
// artifact, or nothing.
func failedCaptureReason(capture *v1alpha1.KernelCacheCapture) string {
	if capture == nil || capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
		return ""
	}
	if capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed ||
		capture.Status.Artifact != nil || capture.Status.KernelCacheRef != nil {
		return ""
	}
	condition := meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType)
	if condition == nil || condition.Status != metav1.ConditionFalse {
		return ""
	}
	return condition.Reason
}

// producedBy reports whether a Pod is the one of the capture's last session.
func producedBy(capture *v1alpha1.KernelCacheCapture, pod *corev1.Pod) bool {
	return failedCapturePod(capture) == pod.Name && !replacesProducer(capture.Status.RuntimeResult, pod)
}

// replacesProducer reports whether a Pod with the name of the Pod that a runtime result comes from
// is a later one. The Pods of a LeaderWorkerSet keep their names when their group restarts. A
// result of an earlier release has no UID: a Pod that was created after its session is another.
func replacesProducer(result map[string]string, pod *corev1.Pod) bool {
	if uid := result[runtimeResultSourcePodUIDKey]; uid != "" {
		return uid != string(pod.UID)
	}
	started, err := time.Parse(time.RFC3339, result[runtimeResultStartedAtKey])
	return err == nil && pod.CreationTimestamp.After(started)
}

// failedCapturePod returns the name of the Pod of the last session. That Pod does not capture
// again: what it would capture has not changed.
func failedCapturePod(capture *v1alpha1.KernelCacheCapture) string {
	if name := capture.Status.RuntimeResult[runtimeResultSourcePodNameKey]; name != "" {
		return name
	}
	if capture.Status.ActiveSession != nil {
		return capture.Status.ActiveSession.PodName
	}
	return ""
}

// claimCapture makes the Pod the producer of a capture that has no result yet, or whose last
// session failed or found nothing new in another Pod, or whose cache outdated reports outdated.
// It starts a session and clears what the last one left. It returns nil when another Pod claimed
// the capture first.
func claimCapture(ctx context.Context, c client.Client, reader client.Reader, key types.NamespacedName, pod *corev1.Pod, outdated func(*v1alpha1.KernelCacheCapture) (string, error)) (*v1alpha1.KernelCacheCapture, error) {
	if reader == nil {
		reader = c
	}
	var claimed *v1alpha1.KernelCacheCapture
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		claimed = nil
		current := &v1alpha1.KernelCacheCapture{}
		if err := reader.Get(ctx, key, current); err != nil {
			return client.IgnoreNotFound(err)
		}
		reason := ""
		if outdated != nil {
			var err error
			if reason, err = outdated(current); err != nil {
				return err
			}
		}
		if !mayCapture(current, pod, reason != "") || (current.Status.ActiveSession != nil && !isTerminalCapture(current)) {
			return nil
		}
		message := "capturing in Pod " + pod.Name
		switch {
		case reason != "":
			message += ", since " + reason
		case unchangedCapture(current):
			message += ", since Pod " + failedCapturePod(current) + " found no new kernels"
		case isTerminalCapture(current):
			if failed := meta.FindStatusCondition(current.Status.Conditions, kernelCacheCaptureReadyConditionType); failed != nil && failed.Message != "" {
				message += " after the last attempt failed: " + failed.Message
			}
		}
		if len(message) > maxCaptureMessageLength {
			message = message[:maxCaptureMessageLength]
		}
		session := &v1alpha1.KernelCacheCaptureSession{
			ID:                 string(uuid.NewUUID()),
			PodName:            pod.Name,
			NodeName:           pod.Spec.NodeName,
			RequestedNodeGroup: pod.Annotations[constants.KernelCacheNodeGroupAnnotationKey],
		}
		desired := current.Status.DeepCopy()
		desired.ActiveSession = session
		desired.RuntimeResult = map[string]string{
			runtimeResultStateKey:            runtimeResultCapturingState,
			runtimeResultMessageKey:          message,
			runtimeResultSourcePodNameKey:    pod.Name,
			runtimeResultSourcePodUIDKey:     string(pod.UID),
			runtimeResultCaptureSessionIDKey: session.ID,
			runtimeResultStartedAtKey:        time.Now().UTC().Format(time.RFC3339),
		}
		desired.Artifact = nil
		desired.CapturedAt = nil
		desired.CapturedCacheSizeBytes = nil
		desired.KernelCacheRef = nil
		desired.Signing = nil
		desired.Phase = v1alpha1.KernelCacheCapturePhaseCapturing
		setCaptureCondition(desired, metav1.ConditionFalse, kernelCacheCaptureReasonCapturing, message, current.Generation)
		current.Status = *desired
		if err := c.Status().Update(ctx, current); err != nil {
			return err
		}
		claimed = current
		return nil
	})
	if apierrors.IsConflict(err) {
		return nil, nil
	}
	return claimed, err
}
