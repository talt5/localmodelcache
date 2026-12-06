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
	"reflect"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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

// isReopenableCapture identifies generated captures that the next Pod of their revision
// captures again: their producer disappeared, or their sidecar could not complete them, such as
// when the registry was down while it pushed. A sidecar that failed never reports again, so the
// new Pod's sidecar claims the capture.
func isReopenableCapture(capture *v1alpha1.KernelCacheCapture) bool {
	return kernelcacheutil.CaptureCanRetry(failedCaptureReason(capture))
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

// failedCapturePod returns the Pod whose capture failed. It does not capture again: its sidecar
// stopped when it failed.
func failedCapturePod(capture *v1alpha1.KernelCacheCapture) string {
	if name := capture.Status.RuntimeResult[runtimeResultSourcePodNameKey]; name != "" {
		return name
	}
	if capture.Status.ActiveSession != nil {
		return capture.Status.ActiveSession.PodName
	}
	return ""
}

// reopenCapture resets stale capture state before a new Pod claims it.
func reopenCapture(ctx context.Context, c client.Client, reader client.Reader, key types.NamespacedName) (*v1alpha1.KernelCacheCapture, error) {
	if reader == nil {
		reader = c
	}
	var reopened *v1alpha1.KernelCacheCapture
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCacheCapture{}
		if err := reader.Get(ctx, key, current); err != nil {
			if apierrors.IsNotFound(err) {
				reopened = nil
				return nil
			}
			return err
		}
		if !isReopenableCapture(current) {
			// Another reconciler may have completed or replaced the capture while
			// this retry was in progress. Leave the newer terminal state alone.
			reopened = nil
			return nil
		}

		reason, message := kernelCacheCaptureReasonRetryingProducerGone, "retrying capture after the producer Pod disappeared"
		if failedCaptureReason(current) == kernelCacheCaptureReasonFailed {
			reason, message = kernelCacheCaptureReasonRetryingFailure, "retrying capture in a new Pod after the last attempt failed"
			if failed := meta.FindStatusCondition(current.Status.Conditions, kernelCacheCaptureReadyConditionType); failed != nil && failed.Message != "" {
				message += ": " + failed.Message
			}
		}
		desired := current.Status.DeepCopy()
		desired.ActiveSession = nil
		desired.RuntimeResult = nil
		desired.Artifact = nil
		desired.CapturedAt = nil
		desired.CapturedCacheSizeBytes = nil
		desired.KernelCacheRef = nil
		desired.Signing = nil
		desired.Phase = v1alpha1.KernelCacheCapturePhasePending
		setCaptureCondition(desired, metav1.ConditionFalse, reason, message, current.Generation)
		if reflect.DeepEqual(current.Status, *desired) {
			reopened = current
			return nil
		}
		current.Status = *desired
		if err := c.Status().Update(ctx, current); err != nil {
			return err
		}
		reopened = current
		return nil
	})
	return reopened, err
}
