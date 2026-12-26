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
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
	kernelcachesecurity "github.com/talt5/localmodelcache/pkg/kernelcache/security"
	kernelcachetypes "github.com/talt5/localmodelcache/pkg/kernelcache/types"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
	"github.com/talt5/localmodelcache/pkg/utils"
)

const (
	runtimeResultStateKey                        = "state"
	runtimeResultMessageKey                      = "message"
	runtimeResultReasonKey                       = "reason"
	runtimeResultImageReferenceKey               = "imageReference"
	runtimeResultCachePathsKey                   = "cachePaths"
	runtimeResultRuntimeInfoKey                  = "runtimeInfo"
	runtimeResultCapturedAtKey                   = "capturedAt"
	runtimeResultCompletedAtKey                  = "completedAt"
	runtimeResultCacheSizeBytesKey               = "cacheSizeBytes"
	runtimeResultKernelsKey                      = "kernels"
	runtimeResultSourcePodNameKey                = kernelcacheutil.RuntimeResultSourcePodNameKey
	runtimeResultSourcePodUIDKey                 = kernelcacheutil.RuntimeResultSourcePodUIDKey
	runtimeResultCaptureSessionIDKey             = kernelcacheutil.RuntimeResultCaptureSessionIDKey
	runtimeResultSucceededState                  = "Succeeded"
	runtimeResultUnchangedState                  = "Unchanged"
	runtimeResultFailedState                     = "Failed"
	runtimeResultWaitingForWorkloadState         = "WaitingForWorkload"
	runtimeResultCapturingState                  = "Capturing"
	runtimeResultPushingState                    = "Pushing"
	kernelCacheCaptureReadyConditionType         = kernelcacheutil.KernelCacheCaptureReadyConditionType
	kernelCacheCaptureReasonPending              = "Pending"
	kernelCacheCaptureReasonWaitingForWorkload   = "WaitingForWorkload"
	kernelCacheCaptureReasonCapturing            = "Capturing"
	kernelCacheCaptureReasonPushing              = "Pushing"
	kernelCacheCaptureReasonComplete             = "CaptureComplete"
	kernelCacheCaptureReasonUnchanged            = "CacheUnchanged"
	kernelCacheCaptureReasonFailed               = kernelcacheutil.KernelCacheCaptureReasonFailed
	kernelCacheCaptureReasonNoKernels            = kernelcacheutil.KernelCacheCaptureReasonNoKernels
	kernelCacheCaptureReasonTooLarge             = kernelcacheutil.KernelCacheCaptureReasonTooLarge
	kernelCacheCaptureReasonProducerGone         = kernelcacheutil.KernelCacheCaptureReasonProducerGone
	kernelCacheCaptureReasonRetryingProducerGone = "RetryingProducerGone"
	kernelCacheCaptureReasonRetryingFailure      = "RetryingAfterFailure"
	kernelCacheCaptureReasonInvalidResult        = "InvalidRuntimeResult"
	runtimeInfoRuntimeImageKey                   = cacheidentity.RuntimeImageFactor
	runtimeInfoCommandHashKey                    = cacheidentity.CommandHashFactor
	runtimeInfoArgsHashKey                       = cacheidentity.ArgsHashFactor
	runtimeInfoModelURIHashKey                   = cacheidentity.ModelURIHashFactor
	runtimeInfoRuntimeArgsHashKey                = cacheidentity.RuntimeArgsHashFactor
	runtimeInfoRuntimeEnvHashKey                 = cacheidentity.RuntimeEnvHashFactor
	runtimeInfoLeaderRuntimeHashKey              = "leaderRuntimeHash"
)

// signingRetryDelay is how soon a failed signing is tried again: the registry may be down, or
// cert-manager may not have issued the signing certificate yet.
const signingRetryDelay = time.Minute

var errCaptureProducerGone = errors.New("capture producer Pod is no longer available")

// KernelCacheCaptureReconciler processes capture results for the workloads, Deployments and
// LeaderWorkerSets, that opt into the kernel cache. A request names a workload by its namespace and
// name, of either kind.
type KernelCacheCaptureReconciler struct {
	client.Client
	Reader   client.Reader
	Recorder events.EventRecorder
}

func (r *KernelCacheCaptureReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	captures := &v1alpha1.KernelCacheCaptureList{}
	if err := r.List(ctx, captures, client.InNamespace(req.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	result := ctrl.Result{}
	// Captures go while the kernel cache is turned off, too, and without their workload.
	for i := range captures.Items {
		if captures.Items[i].Spec.SourceRef.Name != req.Name || captures.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		finalized, err := r.finalizeCapture(ctx, &captures.Items[i])
		if err != nil {
			return ctrl.Result{}, err
		}
		result.RequeueAfter = soonest(result.RequeueAfter, finalized.RequeueAfter)
	}

	kernelCacheConfig, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	// A Deployment and a LeaderWorkerSet can have the same name.
	sourcesPresent := map[string]bool{}
	for i := range captures.Items {
		if captures.Items[i].Spec.SourceRef.Name != req.Name || !captures.Items[i].DeletionTimestamp.IsZero() {
			continue
		}
		// The captures of a workload that is gone or going go with it.
		kind := captures.Items[i].Spec.SourceRef.Kind
		present, known := sourcesPresent[kind]
		if !known && kernelCacheConfig.Enabled {
			if present, err = r.sourcePresent(ctx, &captures.Items[i]); err != nil {
				return ctrl.Result{}, err
			}
			sourcesPresent[kind] = present
		}
		if !present {
			// Nothing else happens to the capture, but its finalizer still follows the image policy:
			// whoever goes back to an earlier release retains the images, and waits until it is gone.
			if err := r.reconcileImageFinalizer(ctx, &captures.Items[i], kernelCacheConfig); err != nil {
				return ctrl.Result{}, err
			}
			continue
		}
		current, err := r.reconcileRuntimeResult(ctx, &captures.Items[i])
		if err != nil {
			return ctrl.Result{}, err
		}
		if current == nil {
			continue
		}
		if err := r.cleanupCaptureIdentities(ctx, current); err != nil {
			return ctrl.Result{}, err
		}
		deleteCapture, err := r.shouldDeleteGeneratedCapture(ctx, current, kernelCacheConfig)
		if err != nil {
			return ctrl.Result{}, err
		}
		if deleteCapture {
			uid := current.UID
			if err := r.Delete(ctx, current, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
				return ctrl.Result{}, err
			}
			continue
		}
		if err := r.reconcileImageFinalizer(ctx, current, kernelCacheConfig); err != nil {
			return ctrl.Result{}, err
		}
		signAgain, err := r.reconcileArtifactSigning(ctx, current, kernelCacheConfig)
		if err != nil {
			return ctrl.Result{}, err
		}
		if signAgain {
			result.RequeueAfter = soonest(result.RequeueAfter, signingRetryDelay)
		}
	}
	return result, nil
}

// sourcePresent reports whether the workload of a capture exists and is not being deleted.
func (r *KernelCacheCaptureReconciler) sourcePresent(ctx context.Context, capture *v1alpha1.KernelCacheCapture) (bool, error) {
	key := client.ObjectKey{Namespace: capture.Namespace, Name: capture.Spec.SourceRef.Name}
	var source client.Object
	var reader client.Reader = r.Client
	switch capture.Spec.SourceRef.Kind {
	case workload.KindDeployment:
		source = &appsv1.Deployment{}
	case workload.KindLeaderWorkerSet:
		leaderWorkerSet := &unstructured.Unstructured{}
		leaderWorkerSet.SetGroupVersionKind(workload.LeaderWorkerSetGVK)
		source = leaderWorkerSet
		// The controller does not cache LeaderWorkerSets, which may not be installed.
		if r.Reader != nil {
			reader = r.Reader
		}
	default:
		return false, nil
	}
	if err := reader.Get(ctx, key, source); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, err
	}
	return source.GetDeletionTimestamp().IsZero(), nil
}

func (r *KernelCacheCaptureReconciler) cleanupCaptureIdentities(ctx context.Context, capture *v1alpha1.KernelCacheCapture) error {
	if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
		return nil
	}
	if capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseComplete &&
		capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseUnchanged &&
		capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed {
		return nil
	}
	if err := r.revokePodAccess(ctx, capture); err != nil {
		return err
	}
	resources := []struct {
		object client.Object
		label  string
	}{
		{object: &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: reporter.RoleBindingName(capture.Name), Namespace: capture.Namespace}}, label: reporter.ManagedLabel},
		{object: &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: reporter.RoleName(capture.Name), Namespace: capture.Namespace}}, label: reporter.ManagedLabel},
		{object: &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: reporter.ServiceAccountName(capture.Name), Namespace: capture.Namespace}}, label: reporter.ManagedLabel},
		{object: &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: registryauth.PusherRoleBindingName(capture.Name), Namespace: capture.Namespace}}, label: registryauth.ManagedLabel},
		{object: &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: registryauth.PusherServiceAccountName(capture.Name), Namespace: capture.Namespace}}, label: registryauth.ManagedLabel},
	}
	for _, resource := range resources {
		if err := r.deleteOwnedCaptureObject(ctx, capture, resource.object, resource.label); err != nil {
			return err
		}
	}
	return nil
}

func (r *KernelCacheCaptureReconciler) revokePodAccess(ctx context.Context, capture *v1alpha1.KernelCacheCapture) error {
	if capture.Status.ActiveSession == nil || capture.Status.ActiveSession.PodName == "" {
		return nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: capture.Namespace, Name: capture.Status.ActiveSession.PodName}, pod); err != nil {
		return client.IgnoreNotFound(err)
	}
	if replacesProducer(capture.Status.RuntimeResult, pod) {
		// It has access of its own, and may be capturing with it.
		return nil
	}
	if err := reporter.Revoke(ctx, r.Client, pod); err != nil {
		return err
	}
	return registryauth.Revoke(ctx, r.Client, pod)
}

func (r *KernelCacheCaptureReconciler) deleteOwnedCaptureObject(ctx context.Context, capture *v1alpha1.KernelCacheCapture, object client.Object, managedLabel string) error {
	current := object.DeepCopyObject().(client.Object)
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(object), current); err != nil {
		return client.IgnoreNotFound(err)
	}
	if current.GetLabels()[managedLabel] != "true" {
		return nil
	}
	owner := metav1.GetControllerOf(current)
	expected := metav1.NewControllerRef(capture, v1alpha1.SchemeGroupVersion.WithKind("KernelCacheCapture"))
	if owner == nil || owner.UID != expected.UID || owner.Name != expected.Name || owner.Kind != expected.Kind || owner.APIVersion != expected.APIVersion {
		return nil
	}
	uid := current.GetUID()
	resourceVersion := current.GetResourceVersion()
	return client.IgnoreNotFound(r.Delete(ctx, current, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}))
}

func (r *KernelCacheCaptureReconciler) shouldDeleteGeneratedCapture(
	ctx context.Context,
	capture *v1alpha1.KernelCacheCapture,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" {
		return false, nil
	}
	if evicted, err := r.failEvictedCapture(ctx, capture); evicted || err != nil {
		return false, err
	}
	if isReopenableProducerGoneCapture(capture) {
		return config.AbandonedCapturePolicy == "delete", nil
	}
	if capture.Status.ActiveSession == nil || capture.Status.ActiveSession.PodName == "" {
		return false, nil
	}
	active := capture.Status.ActiveSession
	if active != nil && capture.Status.RuntimeResult != nil &&
		(capture.Status.RuntimeResult[runtimeResultCaptureSessionIDKey] != active.ID ||
			capture.Status.RuntimeResult[runtimeResultSourcePodNameKey] != active.PodName) {
		return false, nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: capture.Namespace, Name: active.PodName}, pod); err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if pod.Name != "" && producedBy(capture, pod) && pod.DeletionTimestamp == nil &&
		pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return false, nil
	}

	if capture.Status.Phase == v1alpha1.KernelCacheCapturePhaseUnchanged &&
		capture.Status.RuntimeResult[runtimeResultStateKey] == runtimeResultUnchangedState &&
		capture.Status.Artifact == nil && capture.Status.KernelCacheRef == nil {
		return true, nil
	}
	if !captureInProgress(capture.Status.Phase) {
		return false, nil
	}
	if _, err := r.failCapture(ctx, capture, kernelCacheCaptureReasonProducerGone, "capture producer Pod no longer exists"); err != nil {
		return false, err
	}
	return config.AbandonedCapturePolicy == "delete", nil
}

func captureInProgress(phase v1alpha1.KernelCacheCapturePhase) bool {
	return phase == v1alpha1.KernelCacheCapturePhasePending ||
		phase == v1alpha1.KernelCacheCapturePhaseWaitingForWorkload ||
		phase == v1alpha1.KernelCacheCapturePhaseCapturing ||
		phase == v1alpha1.KernelCacheCapturePhasePushing
}

func isTerminalCapture(capture *v1alpha1.KernelCacheCapture) bool {
	if capture == nil {
		return false
	}
	switch capture.Status.Phase {
	case v1alpha1.KernelCacheCapturePhaseComplete,
		v1alpha1.KernelCacheCapturePhaseUnchanged,
		v1alpha1.KernelCacheCapturePhaseFailed:
		return true
	default:
		return false
	}
}

// failEvictedCapture ends a capture for good when the kubelet evicted its Pod while it ran: the next
// Pod that serves could be evicted for it as well, and the one after that. The capture container dies
// before the Pod is marked, so the capture may have failed by then for a reason that allows another
// try.
func (r *KernelCacheCaptureReconciler) failEvictedCapture(ctx context.Context, capture *v1alpha1.KernelCacheCapture) (bool, error) {
	session := capture.Status.ActiveSession
	if session == nil || session.PodName == "" || (!captureInProgress(capture.Status.Phase) && !kernelcacheutil.CaptureCanRetry(failedCaptureReason(capture))) {
		return false, nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: capture.Namespace, Name: session.PodName}, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	name := captureContainerName(session.ID)
	if !producedBy(capture, pod) || !slices.ContainsFunc(pod.Spec.EphemeralContainers, func(container corev1.EphemeralContainer) bool { return container.Name == name }) {
		return false, nil
	}
	var ended *corev1.ContainerStateTerminated
	for index := range pod.Status.EphemeralContainerStatuses {
		if status := &pod.Status.EphemeralContainerStatuses[index]; status.Name == name {
			ended = status.State.Terminated
		}
	}
	if ended == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return false, nil
	}
	evicted, why, err := evictionOf(ctx, reader, pod)
	// The times are in seconds.
	if err != nil || evicted == nil || (ended != nil && ended.FinishedAt.Time.Before(evicted.Add(-time.Second))) {
		return false, err
	}
	message := fmt.Sprintf("the kubelet evicted Pod %s while its cache was captured: %s", pod.Name, strings.TrimSpace(why))
	failed, err := r.failCapture(ctx, capture, kernelcacheutil.KernelCacheCaptureReasonProducerEvicted, message)
	if failed && r.Recorder != nil {
		// The Pod can already have an event that says that its capture container was killed.
		note := utils.EventNote(fmt.Sprintf("KernelCacheCapture %s failed, and no other Pod captures until it is deleted: %s", capture.Name, message))
		r.Recorder.Eventf(pod, capture, corev1.EventTypeWarning, "KernelCacheCaptureFailed", utils.EventAction("CaptureKernelCache", note), "%s", note)
	}
	return true, err
}

// evictionOf returns since when and why the kubelet evicts a Pod, for using too much disk space or
// memory, and nil when it does not. A Pod whose containers end well once they are told to stop ends as
// Succeeded, and its status says nothing of the eviction. The kubelet's event does, and it comes
// before the kubelet stops the first container.
func evictionOf(ctx context.Context, reader client.Reader, pod *corev1.Pod) (*metav1.Time, string, error) {
	const evicted = "Evicted"
	if pod.Status.Phase == corev1.PodFailed && pod.Status.Reason == evicted {
		since := &metav1.Time{}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == corev1.DisruptionTarget {
				since = condition.LastTransitionTime.DeepCopy()
			}
		}
		return since, pod.Status.Message, nil
	}
	events := &corev1.EventList{}
	if err := reader.List(ctx, events, client.InNamespace(pod.Namespace), client.MatchingFields{podUIDOfEvent: string(pod.UID)}); err != nil {
		return nil, "", fmt.Errorf("list the events of Pod %s: %w", pod.Name, err)
	}
	for index := range events.Items {
		if event := &events.Items[index]; event.Reason == evicted && event.Source.Component == "kubelet" {
			return &event.LastTimestamp, event.Message, nil
		}
	}
	return nil, "", nil
}

// podUIDOfEvent is the field of an event that the API server can select by.
const podUIDOfEvent = "involvedObject.uid"

// failCapture ends a capture that is in progress, or that another Pod could try again, and reports
// whether it did.
func (r *KernelCacheCaptureReconciler) failCapture(ctx context.Context, capture *v1alpha1.KernelCacheCapture, reason, message string) (bool, error) {
	failed := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCacheCapture{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(capture), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != capture.UID || (!captureInProgress(current.Status.Phase) && !kernelcacheutil.CaptureCanRetry(failedCaptureReason(current))) {
			return nil
		}
		desired := current.Status.DeepCopy()
		desired.Phase = v1alpha1.KernelCacheCapturePhaseFailed
		setCaptureCondition(desired, metav1.ConditionFalse, reason, message, current.Generation)
		current.Status = *desired
		if err := r.Status().Update(ctx, current); err != nil {
			return err
		}
		failed = true
		return nil
	})
	return failed, err
}

func (r *KernelCacheCaptureReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&appsv1.Deployment{}, builder.WithPredicates(kernelCacheDeploymentPredicate())).
		Watches(&v1alpha1.KernelCacheCapture{}, handler.EnqueueRequestsFromMapFunc(r.captureSourceRequests)).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(r.capturePodSourceRequests), builder.WithPredicates(capturePodPredicate())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.allCaptureSources), builder.WithPredicates(predicate.NewPredicateFuncs(isLocalModelConfigMap))).
		Complete(r)
}

// capturePodPredicate accepts only Pods the kernel cache webhook mapped to a workload.
func capturePodPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		return obj.GetLabels()[constants.KernelCacheWorkloadLabelKey] != ""
	})
}

func (r *KernelCacheCaptureReconciler) capturePodSourceRequests(_ context.Context, object client.Object) []reconcile.Request {
	pod, ok := object.(*corev1.Pod)
	if !ok {
		return nil
	}
	name := workload.RecordedName(pod)
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: pod.Namespace, Name: name}}}
}

func captureSigningSpec(config *kernelcacheconfig.KernelCacheConfig) *v1alpha1.KernelCacheSigningSpec {
	if config.ArtifactSecurity.Mode != string(kernelcachetypes.ModeCert) || config.ArtifactSecurity.Cert.SigningProfileRef == "" {
		return nil
	}
	return &v1alpha1.KernelCacheSigningSpec{
		ProfileRef: &corev1.LocalObjectReference{Name: config.ArtifactSecurity.Cert.SigningProfileRef},
	}
}

func (r *KernelCacheCaptureReconciler) captureSourceRequests(_ context.Context, object client.Object) []reconcile.Request {
	capture, ok := object.(*v1alpha1.KernelCacheCapture)
	if !ok || capture.Spec.SourceRef.Name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: capture.Namespace,
		Name:      capture.Spec.SourceRef.Name,
	}}}
}

func (r *KernelCacheCaptureReconciler) reconcileRuntimeResult(ctx context.Context, capture *v1alpha1.KernelCacheCapture) (*v1alpha1.KernelCacheCapture, error) {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}

	key := client.ObjectKeyFromObject(capture)
	var current *v1alpha1.KernelCacheCapture
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current = &v1alpha1.KernelCacheCapture{}
		if err := reader.Get(ctx, key, current); err != nil {
			if apierrors.IsNotFound(err) {
				current = nil
				return nil
			}
			return err
		}
		return r.reconcileCurrentRuntimeResult(ctx, current)
	})
	if err != nil {
		return nil, err
	}
	return current, nil
}

func (r *KernelCacheCaptureReconciler) reconcileCurrentRuntimeResult(ctx context.Context, capture *v1alpha1.KernelCacheCapture) error {
	// Terminal captures must ignore late runtime reports from the selected
	// producer. Capture-scoped credentials are cleaned up separately.
	if isTerminalCapture(capture) {
		return nil
	}
	state := capture.Status.RuntimeResult[runtimeResultStateKey]
	if capture.Status.ActiveSession == nil {
		if sourcePodName := capture.Status.RuntimeResult[runtimeResultSourcePodNameKey]; sourcePodName != "" {
			capturePod, err := r.capturePod(ctx, capture, capture.Status.RuntimeResult)
			if err != nil {
				return err
			}
			if capturePod == nil {
				if state != runtimeResultSucceededState {
					if state != "" && !isKnownRuntimeResultState(state) {
						return r.failInvalidRuntimeResult(ctx, capture, state)
					}
					return nil
				}
			} else {
				sessionID := capture.Status.RuntimeResult[runtimeResultCaptureSessionIDKey]
				if sessionID == "" {
					return errors.New("runtime result captureSessionID is required for a capture claim")
				}
				capture.Status.ActiveSession = &v1alpha1.KernelCacheCaptureSession{
					ID:                 sessionID,
					PodName:            capturePod.Name,
					NodeName:           capturePod.Spec.NodeName,
					RequestedNodeGroup: capturePod.Annotations[constants.KernelCacheNodeGroupAnnotationKey],
				}
			}
		}
	}

	if state == "" {
		if capture.Status.ActiveSession == nil || capture.Status.Phase == v1alpha1.KernelCacheCapturePhasePending {
			return nil
		}
		desired := capture.Status.DeepCopy()
		desired.Phase = v1alpha1.KernelCacheCapturePhasePending
		setCaptureCondition(desired, metav1.ConditionFalse, kernelCacheCaptureReasonPending, "waiting for the selected capture session", capture.Generation)
		capture.Status = *desired
		return r.Status().Update(ctx, capture)
	}
	if active := capture.Status.ActiveSession; active != nil {
		if capture.Status.RuntimeResult[runtimeResultCaptureSessionIDKey] != active.ID ||
			capture.Status.RuntimeResult[runtimeResultSourcePodNameKey] != active.PodName {
			return nil
		}
	}
	if captureRuntimeResultComplete(capture) {
		return nil
	}

	desired := capture.Status.DeepCopy()
	switch state {
	case runtimeResultWaitingForWorkloadState:
		desired.Phase = v1alpha1.KernelCacheCapturePhaseWaitingForWorkload
		setCaptureCondition(desired, metav1.ConditionFalse, kernelCacheCaptureReasonWaitingForWorkload, runtimeMessage(capture.Status.RuntimeResult, "waiting for workload readiness"), capture.Generation)
	case runtimeResultCapturingState:
		desired.Phase = v1alpha1.KernelCacheCapturePhaseCapturing
		setCaptureCondition(desired, metav1.ConditionFalse, kernelCacheCaptureReasonCapturing, runtimeMessage(capture.Status.RuntimeResult, "capture is in progress"), capture.Generation)
	case runtimeResultPushingState:
		desired.Phase = v1alpha1.KernelCacheCapturePhasePushing
		setCaptureCondition(desired, metav1.ConditionFalse, kernelCacheCaptureReasonPushing, runtimeMessage(capture.Status.RuntimeResult, "cache image is being pushed"), capture.Generation)
	case runtimeResultSucceededState:
		err := r.completeCaptureStatus(ctx, desired, capture)
		if isReadFailure(err) {
			return err
		}
		if err != nil {
			desired.Phase = v1alpha1.KernelCacheCapturePhaseFailed
			reason := kernelCacheCaptureReasonInvalidResult
			if errors.Is(err, errCaptureProducerGone) {
				reason = kernelCacheCaptureReasonProducerGone
				desired.Artifact = nil
				desired.KernelCacheRef = nil
				desired.Signing = nil
			}
			setCaptureCondition(desired, metav1.ConditionFalse, reason, err.Error(), capture.Generation)
		} else {
			desired.Phase = v1alpha1.KernelCacheCapturePhaseComplete
			setCaptureCondition(desired, metav1.ConditionTrue, kernelCacheCaptureReasonComplete, "kernel cache capture completed", capture.Generation)
		}
	case runtimeResultUnchangedState:
		desired.Phase = v1alpha1.KernelCacheCapturePhaseUnchanged
		setCaptureCondition(desired, metav1.ConditionTrue, kernelCacheCaptureReasonUnchanged, runtimeMessage(capture.Status.RuntimeResult, "no new kernel cache directories were created"), capture.Generation)
	case runtimeResultFailedState:
		desired.Phase = v1alpha1.KernelCacheCapturePhaseFailed
		reason := kernelCacheCaptureReasonFailed
		switch result := capture.Status.RuntimeResult[runtimeResultReasonKey]; result {
		case kernelCacheCaptureReasonNoKernels, kernelCacheCaptureReasonTooLarge, kernelcacheutil.KernelCacheCaptureReasonRefused:
			reason = result
		}
		setCaptureCondition(desired, metav1.ConditionFalse, reason, runtimeMessage(capture.Status.RuntimeResult, "kernel cache capture failed"), capture.Generation)
	default:
		return r.failInvalidRuntimeResult(ctx, capture, state)
	}

	if reflect.DeepEqual(capture.Status, *desired) {
		return nil
	}
	capture.Status = *desired
	return r.Status().Update(ctx, capture)
}

func (r *KernelCacheCaptureReconciler) failInvalidRuntimeResult(ctx context.Context, capture *v1alpha1.KernelCacheCapture, state string) error {
	desired := capture.Status.DeepCopy()
	desired.Phase = v1alpha1.KernelCacheCapturePhaseFailed
	desired.Artifact = nil
	desired.KernelCacheRef = nil
	desired.Signing = nil
	setCaptureCondition(
		desired,
		metav1.ConditionFalse,
		kernelCacheCaptureReasonInvalidResult,
		fmt.Sprintf("unsupported runtime result state %q", state),
		capture.Generation,
	)
	if reflect.DeepEqual(capture.Status, *desired) {
		return nil
	}
	capture.Status = *desired
	return r.Status().Update(ctx, capture)
}

func isKnownRuntimeResultState(state string) bool {
	switch state {
	case runtimeResultWaitingForWorkloadState,
		runtimeResultCapturingState,
		runtimeResultPushingState,
		runtimeResultSucceededState,
		runtimeResultUnchangedState,
		runtimeResultFailedState:
		return true
	default:
		return false
	}
}

func captureRuntimeResultComplete(capture *v1alpha1.KernelCacheCapture) bool {
	if capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseComplete || capture.Status.Artifact == nil {
		return false
	}
	switch capture.Status.RuntimeResult[runtimeResultStateKey] {
	case runtimeResultSucceededState:
		return capture.Status.Artifact.ImageReference == capture.Status.RuntimeResult[runtimeResultImageReferenceKey]
	case runtimeResultUnchangedState:
		return capture.Status.KernelCacheRef != nil
	default:
		return false
	}
}

// reconcileArtifactSigning signs the image of a complete capture and records the result. It reports
// whether the signing must be tried again.
func (r *KernelCacheCaptureReconciler) reconcileArtifactSigning(
	ctx context.Context,
	capture *v1alpha1.KernelCacheCapture,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	if !captureRuntimeResultComplete(capture) {
		return false, nil
	}
	if signing := capture.Status.Signing; signing != nil && signing.Mode == artifactSecurityMode(config) &&
		(signing.State == v1alpha1.KernelCacheArtifactSecurityStateSkipped ||
			signing.State == v1alpha1.KernelCacheArtifactSecurityStateSucceeded) {
		return false, nil
	}
	signing := r.signArtifact(ctx, capture, config)
	return signing.State == v1alpha1.KernelCacheArtifactSecurityStateFailed, r.updateCaptureSigningStatus(ctx, capture, signing)
}

// signArtifact signs the image of a capture with the configured signing profile. A capture from
// before signing was turned on names none in its spec, and is signed as well.
func (r *KernelCacheCaptureReconciler) signArtifact(
	ctx context.Context,
	capture *v1alpha1.KernelCacheCapture,
	config *kernelcacheconfig.KernelCacheConfig,
) v1alpha1.KernelCacheSigningStatus {
	mode := artifactSecurityMode(config)
	if mode == artifactSecurityModeNone {
		return v1alpha1.KernelCacheSigningStatus{
			Mode:    mode,
			State:   v1alpha1.KernelCacheArtifactSecurityStateSkipped,
			Reason:  "SigningNotConfigured",
			Message: "artifact signing is not configured",
		}
	}
	failed := func(reason, message string) v1alpha1.KernelCacheSigningStatus {
		return v1alpha1.KernelCacheSigningStatus{
			Mode: mode, State: v1alpha1.KernelCacheArtifactSecurityStateFailed, Reason: reason, Message: message,
		}
	}

	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	signer, err := kernelcachesecurity.NewSigner(ctx, artifactSecurityConfig(config), kernelcachesecurity.NewKubernetesSecretSource(reader))
	if err != nil {
		return failed("SignerUnavailable", err.Error())
	}
	image := capture.Status.Artifact.ImageReference
	registryAccess, err := registry.NewControllerRegistryAccess(ctx, reader, capture.Namespace, config.Registry, image)
	if err != nil {
		return failed(reasonRegistryUnavailable, err.Error())
	}
	result, err := signer.Sign(ctx, kernelcachetypes.SignRequest{
		ImageRef:   image,
		ProfileRef: constants.SystemNamespace + "/" + config.ArtifactSecurity.Cert.SigningProfileRef,
		Claims:     artifactClaims(*capture.Status.Artifact),
		RegistrySettings: kernelcachetypes.RegistrySettings{
			RegistryTransport:     registryAccess.Transport,
			RegistryAuthenticator: registryAccess.Authenticator,
			RegistryInsecure:      registryAccess.Insecure,
		},
	})
	if err != nil {
		return failed("SigningFailed", err.Error())
	}
	if _, digest, _ := strings.Cut(image, "@"); result.Digest != digest {
		return failed("SignedDigestMismatch", fmt.Sprintf("signer returned digest %q for artifact %q", result.Digest, image))
	}
	now := metav1.Now()
	return v1alpha1.KernelCacheSigningStatus{
		Mode:     mode,
		State:    v1alpha1.KernelCacheArtifactSecurityStateSucceeded,
		Signed:   true,
		Reason:   "SigningSucceeded",
		Message:  "artifact signing completed",
		SignedAt: &now,
	}
}

// artifactSecurityModeNone is the mode in the status of a cache that is neither signed nor checked.
const artifactSecurityModeNone = "none"

// artifactSecurityMode is the configured mode, as the status names it.
func artifactSecurityMode(config *kernelcacheconfig.KernelCacheConfig) string {
	if mode := config.ArtifactSecurity.ToSecurityConfig().Mode; mode != kernelcachetypes.ModeDisabled {
		return string(mode)
	}
	return artifactSecurityModeNone
}

// artifactSecurityConfig returns the settings to sign and to verify with. The signing Secret is
// always in the controller's namespace.
func artifactSecurityConfig(config *kernelcacheconfig.KernelCacheConfig) kernelcachetypes.SecurityConfig {
	securityConfig := config.ArtifactSecurity.ToSecurityConfig()
	if securityConfig.Mode == kernelcachetypes.ModeCert && config.ArtifactSecurity.Cert.SigningProfileRef != "" {
		securityConfig.Cert.SigningSecret = constants.SystemNamespace + "/" + config.ArtifactSecurity.Cert.SigningProfileRef
	}
	return securityConfig
}

func (r *KernelCacheCaptureReconciler) updateCaptureSigningStatus(
	ctx context.Context,
	capture *v1alpha1.KernelCacheCapture,
	signing v1alpha1.KernelCacheSigningStatus,
) error {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCacheCapture{}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(capture), current); err != nil {
			return err
		}
		desired := current.Status.DeepCopy()
		desired.Signing = &signing
		switch signing.State {
		case v1alpha1.KernelCacheArtifactSecurityStateFailed:
			setCaptureCondition(desired, metav1.ConditionFalse, signing.Reason, signing.Message, current.Generation)
		case v1alpha1.KernelCacheArtifactSecurityStateSkipped:
			setCaptureCondition(desired, metav1.ConditionTrue, kernelCacheCaptureReasonComplete, "kernel cache capture completed", current.Generation)
		case v1alpha1.KernelCacheArtifactSecurityStateSucceeded:
			setCaptureCondition(desired, metav1.ConditionTrue, kernelCacheCaptureReasonComplete, "kernel cache capture completed and artifact signing succeeded", current.Generation)
		}
		if reflect.DeepEqual(current.Status, *desired) {
			return nil
		}
		current.Status = *desired
		return r.Status().Update(ctx, current)
	})
}

func (r *KernelCacheCaptureReconciler) completeCaptureStatus(ctx context.Context, status *v1alpha1.KernelCacheCaptureStatus, capture *v1alpha1.KernelCacheCapture) error {
	result := capture.Status.RuntimeResult
	imageReference := result[runtimeResultImageReferenceKey]
	if !isDigestReference(imageReference) {
		return errors.New("runtime result imageReference must be a digest-pinned OCI reference")
	}
	if target := capture.Spec.TargetImage; target != "" && !inRepository(imageReference, target) {
		return fmt.Errorf("runtime result imageReference %s is not in the repository of %s", imageReference, target)
	}

	cachePaths, err := captureCachePaths(capture, result)
	if err != nil {
		return err
	}
	if capturedAt := runtimeTime(result); capturedAt != nil {
		status.CapturedAt = capturedAt
	} else if status.CapturedAt == nil {
		now := metav1.Now()
		status.CapturedAt = &now
	}
	if value := result[runtimeResultCacheSizeBytesKey]; value != "" {
		size, err := strconv.ParseInt(value, 10, 64)
		if err != nil || size < 0 {
			return errors.New("runtime result cacheSizeBytes must be a non-negative integer")
		}
		status.CapturedCacheSizeBytes = &size
	}

	runtimeInfo, err := parseRuntimeInfo(result)
	if err != nil {
		return err
	}
	capturePod, err := r.capturePod(ctx, capture, result)
	if err != nil {
		return err
	}
	if capturePod == nil {
		if result[runtimeResultSourcePodNameKey] == "" {
			return errors.New("runtime result sourcePodName is required")
		}
		return errCaptureProducerGone
	}
	target := gpumodel.TargetOf(capture.Spec.GPUModel, capture.Spec.CPUModel)
	if decision, _ := gpumodel.DecisionOf(capturePod); decision != nil && decision.Target() != target {
		return fmt.Errorf("the capture is for %s, and its Pod ran on %s", target, decision.Target())
	}
	for index := range cachePaths {
		requested := cachePaths[index].ContainerName
		if requested == "" {
			requested = capturePod.Annotations[constants.KernelCacheContainerAnnotationKey]
		}
		containerName, err := kernelcacheutil.ResolveRuntimeContainerName(capturePod.Spec.Containers, requested)
		if err != nil {
			return err
		}
		cachePaths[index].ContainerName = containerName
		container := findContainer(capturePod.Spec.Containers, containerName)
		containerPath, err := kernelcacheutil.ResolveContainerPath(container, cachePaths[index].ContainerPath)
		if err != nil {
			return err
		}
		cachePaths[index].ContainerPath = containerPath
		ociPath, err := kernelcacheutil.ResolveOCIPath(cachePaths[index].OCIPath)
		if err != nil {
			return err
		}
		cachePaths[index].OCIPath = ociPath
	}
	runtimeImage, err := runtimeImage(capturePod, cachePaths[0].ContainerName)
	if err != nil {
		return err
	}
	if runtimeImage == "" {
		return errors.New("capture container image is required")
	}
	info := captureconfig.RuntimeInfo{
		RuntimeImage:      runtimeInfo[runtimeInfoRuntimeImageKey],
		ModelURIHash:      runtimeInfo[runtimeInfoModelURIHashKey],
		CommandHash:       runtimeInfo[runtimeInfoCommandHashKey],
		ArgsHash:          runtimeInfo[runtimeInfoArgsHashKey],
		RuntimeArgsHash:   runtimeInfo[runtimeInfoRuntimeArgsHashKey],
		RuntimeEnvHash:    runtimeInfo[runtimeInfoRuntimeEnvHashKey],
		LeaderRuntimeHash: runtimeInfo[runtimeInfoLeaderRuntimeHashKey],
	}
	cacheIdentity, err := info.Identity(capture.Namespace, capture.Spec.SourceRef.Kind, capture.Spec.SourceRef.Name,
		findContainer(capturePod.Spec.Containers, cachePaths[0].ContainerName), capture.Spec.Group)
	if err != nil {
		return err
	}
	artifact := &v1alpha1.KernelCacheArtifact{
		ImageReference: imageReference,
		CachePaths:     cachePaths,
		Identity:       cacheIdentity,
		GPUModel:       capture.Spec.GPUModel,
		CPUModel:       gpumodel.TargetOf(capture.Spec.GPUModel, capture.Spec.CPUModel).CPUModel,
	}
	if !reflect.DeepEqual(status.Artifact, artifact) {
		status.KernelCacheRef = nil
		status.Signing = nil
	}
	status.Artifact = artifact
	return nil
}

func (r *KernelCacheCaptureReconciler) capturePod(ctx context.Context, capture *v1alpha1.KernelCacheCapture, result map[string]string) (*corev1.Pod, error) {
	name := result[runtimeResultSourcePodNameKey]
	if name == "" {
		return nil, nil
	}
	pod := &corev1.Pod{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: capture.Namespace, Name: name}, pod); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if pod.DeletionTimestamp != nil || replacesProducer(result, pod) {
		return nil, nil
	}
	if workload.RecordedName(pod) != capture.Spec.SourceRef.Name {
		return nil, errors.New("capture Pod does not belong to sourceRef")
	}
	generated := capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true"
	if generated && pod.Labels[revisionLabel(capture.Spec.SourceRef.Kind)] == "" {
		return nil, errors.New("generated capture Pod revision label is required")
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	resolved, err := workload.Resolve(ctx, reader, pod)
	if apierrors.IsNotFound(err) || (err == nil && resolved == nil && generated) {
		// The controller resolved it when the Pod claimed the capture. An owner of the Pod is gone since,
		// such as the leader of its group, and the Pod goes with it.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if generated {
		if err := generatedCaptureFitsPod(capture, resolved); err != nil {
			return nil, err
		}
	} else if resolved != nil && resolved.Name != capture.Spec.SourceRef.Name {
		return nil, errors.New("capture Pod ownership chain does not match sourceRef")
	}
	return pod, nil
}

// isReadFailure reports whether an error says that the API server could not be read, and nothing
// about what was read.
func isReadFailure(err error) bool {
	var status apierrors.APIStatus
	var network net.Error
	return errors.As(err, &status) || errors.As(err, &network) || errors.Is(err, context.Canceled)
}

// revisionLabel returns the label that names the revision of a Pod of a workload of the kind.
func revisionLabel(kind string) string {
	if kind == workload.KindLeaderWorkerSet {
		return workload.LeaderWorkerSetRevisionLabel
	}
	return appsv1.DefaultDeploymentUniqueLabelKey
}

// generatedCaptureFitsPod checks that a capture that the controller created is the one of the
// Pod's workload: of its workload and revision, of its place in its group, and owned as the
// controller owns the captures of the Pod's revision.
func generatedCaptureFitsPod(capture *v1alpha1.KernelCacheCapture, resolved *workload.Workload) error {
	if resolved.Kind != capture.Spec.SourceRef.Kind || resolved.Name != capture.Spec.SourceRef.Name {
		return errors.New("capture Pod workload revision does not match sourceRef")
	}
	owner := metav1.GetControllerOf(capture)
	expected := resolved.CaptureOwner
	if owner == nil || owner.Kind != expected.Kind || owner.APIVersion != expected.APIVersion || owner.UID != expected.UID {
		return errors.New("capture Pod workload revision does not match capture owner")
	}
	if !reflect.DeepEqual(capture.Spec.Group, captureGroup(resolved)) {
		return errors.New("capture Pod is at another place in its group than the capture is for")
	}
	target := gpumodel.TargetOf(capture.Spec.GPUModel, capture.Spec.CPUModel)
	if capture.Name != constants.KernelCacheCaptureRevisionName(resolved.Name, resolved.CaptureID(), target.Name()) {
		return errors.New("capture Pod workload revision does not match the capture")
	}
	return nil
}

func runtimeImage(pod *corev1.Pod, containerName string) (string, error) {
	container := findContainer(pod.Spec.Containers, containerName)
	if container == nil {
		return "", fmt.Errorf("capture container %q was not found in source Pod", containerName)
	}
	return container.Image, nil
}

func findContainer(containers []corev1.Container, name string) *corev1.Container {
	for index := range containers {
		if containers[index].Name == name {
			return &containers[index]
		}
	}
	return nil
}

func parseRuntimeInfo(result map[string]string) (map[string]string, error) {
	value := result[runtimeResultRuntimeInfoKey]
	if value == "" {
		return nil, errors.New("runtime result runtimeInfo with modelURIHash is required")
	}
	info := map[string]string{}
	if err := json.Unmarshal([]byte(value), &info); err != nil {
		return nil, fmt.Errorf("runtime result runtimeInfo is invalid: %w", err)
	}
	if info[runtimeInfoModelURIHashKey] == "" {
		return nil, errors.New("runtimeInfo.modelURIHash is required")
	}
	for _, key := range []string{runtimeInfoCommandHashKey, runtimeInfoArgsHashKey, runtimeInfoModelURIHashKey, runtimeInfoRuntimeArgsHashKey, runtimeInfoRuntimeEnvHashKey, runtimeInfoLeaderRuntimeHashKey} {
		if value := info[key]; value != "" && !cacheidentity.IsSHA256(value) {
			return nil, fmt.Errorf("runtimeInfo.%s must be a SHA-256 value", key)
		}
	}
	return info, nil
}

// captureCachePaths returns the cache paths of the Pod that captured. The spec of a capture that the
// controller made has those of the first Pod that did, and a later one can have its cache elsewhere,
// such as after an upgrade.
func captureCachePaths(capture *v1alpha1.KernelCacheCapture, result map[string]string) ([]v1alpha1.KernelCachePath, error) {
	value := result[runtimeResultCachePathsKey]
	generated := capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true"
	if len(capture.Spec.CachePaths) > 0 && (!generated || value == "") {
		return append([]v1alpha1.KernelCachePath(nil), capture.Spec.CachePaths...), nil
	}
	if value == "" {
		return nil, errors.New("runtime result cachePaths is required when capture spec cachePaths is empty")
	}
	var paths []v1alpha1.KernelCachePath
	if err := json.Unmarshal([]byte(value), &paths); err != nil {
		return nil, fmt.Errorf("runtime result cachePaths is invalid: %w", err)
	}
	if len(paths) == 0 {
		return nil, errors.New("runtime result cachePaths must not be empty")
	}
	return paths, nil
}

func runtimeMessage(result map[string]string, fallback string) string {
	if message := result[runtimeResultMessageKey]; message != "" {
		return message
	}
	if reason := result[runtimeResultReasonKey]; reason != "" {
		return reason
	}
	return fallback
}

func runtimeTime(result map[string]string) *metav1.Time {
	value := result[runtimeResultCapturedAtKey]
	if value == "" {
		value = result[runtimeResultCompletedAtKey]
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return nil
	}
	observed := metav1.NewTime(parsed)
	return &observed
}

func setCaptureCondition(status *v1alpha1.KernelCacheCaptureStatus, conditionStatus metav1.ConditionStatus, reason, message string, generation int64) {
	meta.SetStatusCondition(&status.Conditions, metav1.Condition{
		Type:               kernelCacheCaptureReadyConditionType,
		Status:             conditionStatus,
		ObservedGeneration: generation,
		Reason:             reason,
		Message:            message,
	})
}

func isDigestReference(value string) bool {
	if !strings.Contains(value, "@sha256:") {
		return false
	}
	parts := strings.Split(value, "@sha256:")
	return len(parts) == 2 && parts[0] != "" && len(parts[1]) == 64 && isLowerHex(parts[1])
}

func isLowerHex(value string) bool {
	for _, character := range value {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return value != ""
}
