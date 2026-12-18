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
	"errors"
	"fmt"
	"reflect"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// KernelCacheCaptureControllerReconciler prepares capture identities in workload namespaces.
type KernelCacheCaptureControllerReconciler struct {
	client.Client
	Clientset              kubernetes.Interface
	Reader                 client.Reader
	OperatorNamespace      string
	OperatorServiceAccount string
	Recorder               events.EventRecorder
}

func (r *KernelCacheCaptureControllerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ns := req.Namespace
	if ns == "" {
		return ctrl.Result{}, nil
	}
	namespace := &corev1.Namespace{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Name: ns}, namespace); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if namespace.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	cfg, err := kernelcacheconfig.Load(ctx, r.Reader)
	if err != nil {
		return ctrl.Result{}, err
	}
	capturePod, plan, target, deployment, result, err := r.capturePodFor(ctx, req)
	if err != nil || result.RequeueAfter > 0 {
		return result, err
	}
	isCapturePod := capturePod != nil
	captureEnabled := cfg.Enabled
	if captureEnabled {
		if !isCapturePod {
			captureEnabled, err = r.hasCaptureWorkload(ctx, ns, cfg)
			if err != nil {
				return ctrl.Result{}, err
			}
		}
	}
	if !captureEnabled {
		if !cfg.Enabled || cfg.Registry.Auth.Type != kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
			if err := r.cleanupControllerRegistryBindings(ctx, ns); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, r.cleanupTokenRequesterBinding(ctx, ns)
	}
	if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		if err := r.ensureControllerRegistryBindings(ctx, ns, cfg.Registry); err != nil {
			return ctrl.Result{}, err
		}
	} else {
		if err := r.cleanupControllerRegistryBindings(ctx, ns); err != nil {
			return ctrl.Result{}, err
		}
		// Only registry tokens need it, since the capture container reports nothing itself.
		if err := r.cleanupTokenRequesterBinding(ctx, ns); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !isCapturePod {
		return ctrl.Result{}, nil
	}
	return r.reconcileCapturePod(ctx, capturePod, plan, deployment, cfg, target)
}

// capturePodFor returns the Pod of a request when it is a Pod that can capture: the webhook gave
// it a capture plan, and its linker found its GPU model, or on a node without an NVIDIA GPU its CPU
// model, and loaded no cache.
func (r *KernelCacheCaptureControllerReconciler) capturePodFor(ctx context.Context, req ctrl.Request) (*corev1.Pod, captureconfig.Plan, gpumodel.Target, *appsv1.Deployment, ctrl.Result, error) {
	pod := &corev1.Pod{}
	if err := r.Reader.Get(ctx, req.NamespacedName, pod); err != nil {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, nil
	}
	plan, found, err := captureconfig.PlanOf(pod)
	if err != nil || !found {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, err
	}
	decision, _ := gpumodel.DecisionOf(pod)
	if decision == nil || !decision.Identified || decision.KernelCache != "" {
		// The linker has not finished, and its result brings the Pod back. Or the Pod has
		// nothing to capture: it loaded a cache, or nobody knows for which GPU or CPU model its
		// kernels are.
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, nil
	}
	deployment, err := workload.ResolveDeployment(ctx, r.Reader, pod)
	if apierrors.IsNotFound(err) {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if err != nil || deployment == nil {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, err
	}
	return pod, plan, decision.Target(), deployment, ctrl.Result{}, nil
}

// reconcileCapturePod lets a Pod capture the kernels of its GPU or CPU model. The first Pod whose runtime
// is ready claims the capture. The controller then adds the capture container to it and records
// its result. Another Pod takes over when that capture fails.
func (r *KernelCacheCaptureControllerReconciler) reconcileCapturePod(
	ctx context.Context,
	pod *corev1.Pod,
	plan captureconfig.Plan,
	deployment *appsv1.Deployment,
	cfg *kernelcacheconfig.KernelCacheConfig,
	target gpumodel.Target,
) (ctrl.Result, error) {
	captureName, err := r.ensureCaptureForPod(ctx, pod, deployment, cfg, plan, target)
	if err != nil || captureName == "" {
		return ctrl.Result{}, err
	}
	capture := &v1alpha1.KernelCacheCapture{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: captureName}, capture); err != nil {
		return ctrl.Result{}, err
	}
	if session := capture.Status.ActiveSession; session != nil && session.PodName == pod.Name && !isTerminalCapture(capture) {
		return r.followCapture(ctx, pod, plan, capture, cfg)
	}
	if !mayCapture(capture, pod) {
		return ctrl.Result{}, nil
	}
	if !runtimeReady(pod, plan.CachePaths[0].ContainerName) {
		// The update that makes the runtime ready brings the Pod back.
		return ctrl.Result{}, nil
	}
	if session := capture.Status.ActiveSession; session != nil && !isTerminalCapture(capture) {
		// Another Pod captures. This one takes over if that capture fails.
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	claimed, err := claimCapture(ctx, r.Client, r.Reader, client.ObjectKeyFromObject(capture), pod)
	if err != nil {
		return ctrl.Result{}, err
	}
	if claimed == nil {
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	return r.followCapture(ctx, pod, plan, claimed, cfg)
}

// mayCapture reports whether the Pod may capture: it has not captured yet, and the capture has no
// result yet, or its last session failed or found nothing new in another Pod. A Pod captures once,
// so that the Pods of a revision whose captures fail or find nothing do not take turns.
func mayCapture(capture *v1alpha1.KernelCacheCapture, pod *corev1.Pod) bool {
	if hasCaptureContainer(pod) {
		return false
	}
	if !isTerminalCapture(capture) {
		return true
	}
	return isReopenableCapture(capture) && failedCapturePod(capture) != pod.Name
}

// followCapture starts the capture container of the Pod's session, keeps its registry token
// fresh, and records its result once it ended.
func (r *KernelCacheCaptureControllerReconciler) followCapture(
	ctx context.Context,
	pod *corev1.Pod,
	plan captureconfig.Plan,
	capture *v1alpha1.KernelCacheCapture,
	cfg *kernelcacheconfig.KernelCacheConfig,
) (ctrl.Result, error) {
	session := capture.Status.ActiveSession
	startedAt, found := sessionStart(capture)
	if !found {
		// A session of an earlier release, which its sidecar reports.
		return ctrl.Result{}, nil
	}
	name := captureContainerName(session.ID)
	if !hasEphemeralContainer(pod, name) {
		container, err := captureContainer(pod, plan, capture, session.ID, cfg)
		if err != nil {
			return ctrl.Result{}, r.recordCaptureResult(ctx, capture, plan, failedCaptureResult(fmt.Sprintf("cannot capture in Pod %s: %s", pod.Name, err)))
		}
		if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
			if result, err := r.issueRegistryAccess(ctx, pod, capture, cfg); err != nil || result.RequeueAfter > 0 {
				return result, err
			}
		}
		updated := pod.DeepCopy()
		updated.Spec.EphemeralContainers = append(updated.Spec.EphemeralContainers, container)
		if err := r.SubResource("ephemeralcontainers").Update(ctx, updated); err != nil {
			if apierrors.IsNotFound(err) {
				return ctrl.Result{}, nil
			}
			if apierrors.IsConflict(err) {
				// The kubelet changed the Pod's status since the cache saw it, as it often does
				// just after the Pod became ready. The update carries the version that was read,
				// so it never adds a container to a Pod that the cache does not show.
				return ctrl.Result{RequeueAfter: conflictRetryInterval}, nil
			}
			if apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
				// The platform refuses the container, such as by its security policy, and would
				// refuse it in every Pod of the revision.
				result := failedCaptureResult(fmt.Sprintf("Kubernetes refused the capture container in Pod %s: %s", pod.Name, err))
				result[runtimeResultReasonKey] = kernelcacheutil.KernelCacheCaptureReasonRefused
				return ctrl.Result{}, r.recordCaptureResult(ctx, capture, plan, result)
			}
			return ctrl.Result{}, err
		}
		ctrl.LoggerFrom(ctx).Info("Started the kernel cache capture", "pod", pod.Name, "capture", capture.Name, "container", name)
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	if result, done := captureContainerResult(pod, session.ID, startedAt, time.Now()); done {
		return ctrl.Result{}, r.recordCaptureResult(ctx, capture, plan, result)
	}
	if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		if result, err := r.issueRegistryAccess(ctx, pod, capture, cfg); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
}

// issueRegistryAccess creates or renews the Secret that gives the Pod's capture container its
// registry token. The kubelet updates the Pod's registry access volume from it.
func (r *KernelCacheCaptureControllerReconciler) issueRegistryAccess(ctx context.Context, pod *corev1.Pod, capture *v1alpha1.KernelCacheCapture, cfg *kernelcacheconfig.KernelCacheConfig) (ctrl.Result, error) {
	if r.Clientset == nil {
		return ctrl.Result{}, errors.New("kernelcache registry access requires a Kubernetes clientset")
	}
	if err := r.ensureTokenRequesterBinding(ctx, pod.Namespace); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.ensurePusherIdentityForCapture(ctx, capture, cfg.Registry); err != nil {
		return ctrl.Result{}, err
	}
	if _, err := (&registryauth.Credentials{Client: r.Clientset}).IssueForCapture(ctx, pod, capture.Name, cfg.Registry); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsGone(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, fmt.Errorf("issue capture registry access: %w", err)
	}
	return ctrl.Result{}, nil
}

// recordCaptureResult records the result of the capture's session. The capture reconciler
// completes the capture from it.
func (r *KernelCacheCaptureControllerReconciler) recordCaptureResult(ctx context.Context, capture *v1alpha1.KernelCacheCapture, plan captureconfig.Plan, result map[string]string) error {
	session := *capture.Status.ActiveSession
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCacheCapture{}
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(capture), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		active := current.Status.ActiveSession
		if active == nil || active.ID != session.ID || isTerminalCapture(current) ||
			current.Status.RuntimeResult[runtimeResultStateKey] != runtimeResultCapturingState {
			return nil
		}
		status, err := captureResultStatus(result, plan, active, current.Status.RuntimeResult[runtimeResultStartedAtKey])
		if err != nil {
			return err
		}
		current.Status.RuntimeResult = status
		return r.Status().Update(ctx, current)
	})
}

// ensureCaptureForPod returns the name of the capture for the Pod's revision and GPU model, and
// creates it when there is none. It returns no name when the Pod cannot capture.
func (r *KernelCacheCaptureControllerReconciler) ensureCaptureForPod(ctx context.Context, pod *corev1.Pod, deployment *appsv1.Deployment, cfg *kernelcacheconfig.KernelCacheConfig, plan captureconfig.Plan, target gpumodel.Target) (string, error) {
	if deployment == nil {
		return "", errors.New("capture Pod has no resolved Deployment")
	}
	revisionID := pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	if revisionID == "" {
		return "", nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	revision, resolveErr := workload.ResolveDeploymentRevision(ctx, reader, pod)
	if resolveErr != nil {
		return "", resolveErr
	}
	if revision == nil || revision.Source.UID != deployment.UID {
		return "", errors.New("capture Pod workload revision could not be validated")
	}
	ownerRef := metav1.NewControllerRef(revision.ReplicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))
	// The KCC should be garbage-collected with its ReplicaSet, but it must not
	// block ReplicaSet deletion. Setting blockOwnerDeletion requires permission
	// to update the owner's finalizers, which the kernel-cache controller does
	// not need and should not hold.
	blockOwnerDeletion := false
	ownerRef.BlockOwnerDeletion = &blockOwnerDeletion
	name := constants.KernelCacheCaptureRevisionName(deployment.Name, revisionID, target.Name())
	if name == "" {
		return "", nil
	}
	usable := func(capture *v1alpha1.KernelCacheCapture) (string, error) {
		if fits, err := r.existingCaptureFits(ctx, capture, deployment, ownerRef); err != nil || !fits {
			return "", err
		}
		return name, nil
	}
	current := &v1alpha1.KernelCacheCapture{}
	getErr := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: name}, current)
	if getErr == nil {
		return usable(current)
	}
	if !apierrors.IsNotFound(getErr) {
		return "", getErr
	}
	cachePaths := append([]v1alpha1.KernelCachePath(nil), plan.CachePaths...)
	for index := range cachePaths {
		ociPath, resolveErr := kernelcacheutil.ResolveOCIPath(cachePaths[index].OCIPath)
		if resolveErr != nil {
			return "", resolveErr
		}
		cachePaths[index].OCIPath = ociPath
	}

	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: pod.Namespace,
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
			OwnerReferences: []metav1.OwnerReference{
				*ownerRef,
			},
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef:   v1alpha1.KernelCacheSourceRef{Kind: constants.KernelCacheWorkloadKind, Name: deployment.Name},
			GPUModel:    target.GPUModel,
			CPUModel:    target.CPUModel,
			TargetImage: constants.KernelCacheGPUTargetImage(plan.TargetImage, target.Name()),
			CachePaths:  cachePaths,
		},
	}
	capture.Spec.Signing = captureSigningSpec(cfg)
	if err := r.Create(ctx, capture); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", err
		}
		current = &v1alpha1.KernelCacheCapture{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: name}, current); err != nil {
			return "", err
		}
		return usable(current)
	}
	return name, nil
}

// existingCaptureFits checks a capture that has the name of the revision's capture. The
// controller adopts one that it created and whose owner is gone, such as one restored from a
// backup. Any other capture stays as it is, and the Pod does not capture: a warning event on the
// capture says why, instead of an error that the controller would retry forever.
func (r *KernelCacheCaptureControllerReconciler) existingCaptureFits(ctx context.Context, capture *v1alpha1.KernelCacheCapture, deployment *appsv1.Deployment, ownerRef *metav1.OwnerReference) (bool, error) {
	sourceMatches := captureSourceMatches(capture, deployment)
	if sourceMatches && captureOwnerMatches(capture, ownerRef) {
		return true, nil
	}
	owner := metav1.GetControllerOf(capture)
	staleOwner := owner == nil || (owner.Kind == ownerRef.Kind && owner.Name == ownerRef.Name && owner.UID != ownerRef.UID)
	if sourceMatches && staleOwner && capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true" {
		patch := client.MergeFrom(capture.DeepCopy())
		references := []metav1.OwnerReference{*ownerRef}
		for _, reference := range capture.OwnerReferences {
			if reference.Controller == nil || !*reference.Controller {
				references = append(references, reference)
			}
		}
		capture.OwnerReferences = references
		if err := r.Patch(ctx, capture, patch); err != nil {
			return false, fmt.Errorf("adopt capture %s/%s: %w", capture.Namespace, capture.Name, err)
		}
		return true, nil
	}
	message := "the capture was not created by the kernel cache controller for this revision, so no Pod captures into it; delete it, and the next Pod of the revision captures"
	if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true" {
		message = fmt.Sprintf("the capture belongs to another workload than Deployment %s, so no Pod captures into it; delete it, and the next Pod of the revision captures", deployment.Name)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(capture, nil, corev1.EventTypeWarning, "CaptureNotUsed", "AdmitCapturePod", message)
	}
	return false, nil
}

func captureSourceMatches(capture *v1alpha1.KernelCacheCapture, deployment *appsv1.Deployment) bool {
	if capture == nil || deployment == nil {
		return false
	}
	ref := capture.Spec.SourceRef
	return ref.Kind == constants.KernelCacheWorkloadKind &&
		ref.Name == deployment.Name &&
		capture.Namespace == deployment.Namespace
}

func captureOwnerMatches(capture *v1alpha1.KernelCacheCapture, expected *metav1.OwnerReference) bool {
	if capture == nil || expected == nil {
		return false
	}
	owner := metav1.GetControllerOf(capture)
	return owner != nil && owner.UID == expected.UID && owner.Kind == expected.Kind && owner.APIVersion == expected.APIVersion && owner.Name == expected.Name
}

func captureOwnerReference(capture *v1alpha1.KernelCacheCapture) *metav1.OwnerReference {
	owner := metav1.NewControllerRef(capture, v1alpha1.SchemeGroupVersion.WithKind("KernelCacheCapture"))
	blockOwnerDeletion := false
	owner.BlockOwnerDeletion = &blockOwnerDeletion
	return owner
}

func (r *KernelCacheCaptureControllerReconciler) ensureTokenRequesterBinding(ctx context.Context, namespace string) error {
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: registryauth.TokenRequesterRole, Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: registryauth.TokenRequesterRole},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: r.OperatorServiceAccount, Namespace: r.OperatorNamespace}},
	}
	return r.ensureRoleBinding(ctx, binding, registryauth.TokenRequesterManagedLabel)
}

// cleanupTokenRequesterBinding deletes the binding that lets the controller request tokens in a
// namespace that needs none.
func (r *KernelCacheCaptureControllerReconciler) cleanupTokenRequesterBinding(ctx context.Context, namespace string) error {
	binding := &rbacv1.RoleBinding{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: registryauth.TokenRequesterRole}, binding); err != nil {
		return client.IgnoreNotFound(err)
	}
	if binding.Labels[registryauth.TokenRequesterManagedLabel] != "true" {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}))
}

func (r *KernelCacheCaptureControllerReconciler) ensureManagedServiceAccountWithOwner(ctx context.Context, namespace, name, label string, owner *metav1.OwnerReference) error {
	automount := false
	desired := &corev1.ServiceAccount{
		ObjectMeta:                   metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{label: "true"}},
		AutomountServiceAccountToken: &automount,
	}
	if owner != nil {
		desired.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	current := &corev1.ServiceAccount{}
	err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err == nil {
			return nil
		} else if !apierrors.IsAlreadyExists(err) {
			return err
		}
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desired), current); err != nil {
			return err
		}
	}
	if err != nil {
		return err
	}
	if current.Labels[label] != "true" {
		return fmt.Errorf("reserved ServiceAccount %s/%s already exists and is not managed by kernelcache", namespace, name)
	}
	if owner != nil {
		currentOwner := metav1.GetControllerOf(current)
		if currentOwner == nil || currentOwner.UID != owner.UID {
			return fmt.Errorf("reserved ServiceAccount %s/%s has a different owner", namespace, name)
		}
	}
	if current.AutomountServiceAccountToken == nil || *current.AutomountServiceAccountToken {
		base := current.DeepCopy()
		current.AutomountServiceAccountToken = desired.AutomountServiceAccountToken
		if err := r.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
	}
	return nil
}

func (r *KernelCacheCaptureControllerReconciler) ensureRoleBinding(ctx context.Context, desired *rbacv1.RoleBinding, label string) error {
	if desired.Labels == nil {
		desired.Labels = map[string]string{}
	}
	desired.Labels[label] = "true"
	current := &rbacv1.RoleBinding{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desired), current); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		err = r.Create(ctx, desired)
		if err == nil {
			return nil
		}
		if apierrors.IsAlreadyExists(err) {
			if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desired), current); err != nil {
				return err
			}
		} else {
			return err
		}
	}
	if current.Labels[label] != "true" || current.RoleRef != desired.RoleRef {
		return fmt.Errorf("reserved RoleBinding %s/%s conflicts with a KernelCache-managed identity", desired.Namespace, desired.Name)
	}
	if desiredOwner := metav1.GetControllerOf(desired); desiredOwner != nil {
		currentOwner := metav1.GetControllerOf(current)
		if currentOwner == nil || currentOwner.UID != desiredOwner.UID {
			return fmt.Errorf("reserved RoleBinding %s/%s has a different owner", desired.Namespace, desired.Name)
		}
	}
	if reflect.DeepEqual(current.Subjects, desired.Subjects) {
		return nil
	}
	base := current.DeepCopy()
	current.Subjects = desired.Subjects
	return r.Patch(ctx, current, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// kernelCacheDeployment reports whether a Deployment's Pods opt into the kernel cache.
func kernelCacheDeployment(obj client.Object) bool {
	deployment, ok := obj.(*appsv1.Deployment)
	return ok && deployment.Spec.Template.Annotations[constants.KernelCacheSupportedAnnotationKey] == "true"
}

// captureEnabled reports whether the Pods of an opted-in Deployment may capture.
func captureEnabled(deployment *appsv1.Deployment, cfg *kernelcacheconfig.KernelCacheConfig) bool {
	if deployment.GetDeletionTimestamp() != nil || !kernelCacheDeployment(deployment) {
		return false
	}
	value, set := deployment.Spec.Template.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey]
	if set {
		return value == "true"
	}
	return cfg.DefaultSidecarInjection
}

func (r *KernelCacheCaptureControllerReconciler) hasCaptureWorkload(ctx context.Context, ns string, cfg *kernelcacheconfig.KernelCacheConfig) (bool, error) {
	deployments := &appsv1.DeploymentList{}
	if err := r.List(ctx, deployments, client.InNamespace(ns)); err != nil {
		return false, err
	}
	for i := range deployments.Items {
		if captureEnabled(&deployments.Items[i], cfg) {
			return true, nil
		}
	}
	return false, nil
}

func (r *KernelCacheCaptureControllerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.OperatorNamespace == "" || r.OperatorServiceAccount == "" {
		return errors.New("kernelcache capture identity requires operator identity")
	}
	if r.Reader == nil {
		r.Reader = mgr.GetAPIReader()
	}
	// A Pod that can capture comes back when its linker finished, its runtime became ready, and
	// its capture container started or ended.
	capturePodEvents := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isCapturePod(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			pod, ok := e.ObjectNew.(*corev1.Pod)
			old, oldOK := e.ObjectOld.(*corev1.Pod)
			return ok && oldOK && isCapturePod(pod) && !reflect.DeepEqual(old.Status, pod.Status)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	b := ctrl.NewControllerManagedBy(mgr).Named("kernelcache-capture").
		For(&appsv1.Deployment{}, builder.WithPredicates(kernelCacheDeploymentPredicate())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.captureConfigRequests), builder.WithPredicates(predicate.NewPredicateFuncs(isLocalModelConfigMap))).
		Watches(&rbacv1.RoleBinding{}, handler.EnqueueRequestsFromMapFunc(r.tokenRequesterBindingRequests), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			switch obj.GetName() {
			case registryauth.TokenRequesterRole,
				registryauth.ControllerPushRoleBindingName,
				registryauth.ControllerPullRoleBindingName:
				return true
			default:
				return false
			}
		}))).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			pod, ok := obj.(*corev1.Pod)
			if !ok || !isCapturePod(pod) {
				return nil
			}
			return []reconcile.Request{{NamespacedName: client.ObjectKeyFromObject(obj)}}
		}), builder.WithPredicates(capturePodEvents))
	return b.Complete(r)
}

// kernelCacheDeploymentPredicate passes events for Deployments whose Pods opt into the kernel
// cache, including an update that removes the opt-in.
func kernelCacheDeploymentPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return kernelCacheDeployment(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return kernelCacheDeployment(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return kernelCacheDeployment(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return kernelCacheDeployment(e.ObjectOld) || kernelCacheDeployment(e.ObjectNew)
		},
	}
}

func (r *KernelCacheCaptureControllerReconciler) tokenRequesterBindingRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	deployments := &appsv1.DeploymentList{}
	if err := r.List(ctx, deployments, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	requests := make([]reconcile.Request, 0, len(deployments.Items))
	for index := range deployments.Items {
		if kernelCacheDeployment(&deployments.Items[index]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&deployments.Items[index])})
		}
	}
	return requests
}

// isCapturePod reports whether the webhook gave the Pod a capture plan.
func isCapturePod(pod *corev1.Pod) bool {
	if pod == nil || pod.Labels[constants.KernelCacheWorkloadLabelKey] == "" {
		return false
	}
	_, found, _ := captureconfig.PlanOf(pod)
	return found
}

func (r *KernelCacheCaptureControllerReconciler) captureConfigRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	if !isLocalModelConfigMap(obj) {
		return nil
	}
	namespaces := map[string]struct{}{}
	deployments := &appsv1.DeploymentList{}
	if err := r.List(ctx, deployments); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "List capture identity workloads")
		return nil
	}
	for index := range deployments.Items {
		if kernelCacheDeployment(&deployments.Items[index]) {
			namespaces[deployments.Items[index].Namespace] = struct{}{}
		}
	}
	requests := make([]reconcile.Request, 0, len(namespaces))
	for ns := range namespaces {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "capture-config"}})
	}
	return requests
}
