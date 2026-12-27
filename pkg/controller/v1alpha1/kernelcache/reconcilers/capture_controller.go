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
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
	capturePod, plan, target, resolved, result, err := r.capturePodFor(ctx, req)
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
	return r.reconcileCapturePod(ctx, capturePod, plan, resolved, cfg, target)
}

// capturePodFor returns the Pod of a request when it is a Pod that can capture: the webhook gave
// it a capture plan, and its linker found its GPU model, or on a node without an NVIDIA GPU its CPU
// model, and loaded no cache.
func (r *KernelCacheCaptureControllerReconciler) capturePodFor(ctx context.Context, req ctrl.Request) (*corev1.Pod, captureconfig.Plan, gpumodel.Target, *workload.Workload, ctrl.Result, error) {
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
	resolved, err := workload.Resolve(ctx, r.Reader, pod)
	if apierrors.IsNotFound(err) {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}
	if err != nil || resolved == nil {
		return nil, captureconfig.Plan{}, gpumodel.Target{}, nil, ctrl.Result{}, err
	}
	return pod, plan, decision.Target(), resolved, ctrl.Result{}, nil
}

// reconcileCapturePod lets a Pod capture the kernels of its GPU or CPU model. The first Pod whose runtime
// compiled claims the capture. The controller then adds the capture container to it and records
// its result. Another Pod takes over when that capture fails.
func (r *KernelCacheCaptureControllerReconciler) reconcileCapturePod(
	ctx context.Context,
	pod *corev1.Pod,
	plan captureconfig.Plan,
	resolved *workload.Workload,
	cfg *kernelcacheconfig.KernelCacheConfig,
	target gpumodel.Target,
) (ctrl.Result, error) {
	captureName, err := r.ensureCaptureForPod(ctx, pod, resolved, cfg, plan, target)
	if err != nil || captureName == "" {
		return ctrl.Result{}, err
	}
	capture := &v1alpha1.KernelCacheCapture{}
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: pod.Namespace, Name: captureName}, capture); err != nil {
		return ctrl.Result{}, err
	}
	if capture.Status.ActiveSession != nil && producedBy(capture, pod) && !isTerminalCapture(capture) {
		return r.followCapture(ctx, pod, plan, capture, cfg)
	}
	outdated, wait, err := r.outdatedCapture(ctx, capture, pod, plan)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !mayCapture(capture, pod, outdated != "") {
		if wait && !hasCaptureContainer(pod) {
			return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
		}
		return ctrl.Result{}, nil
	}
	worker := resolved.Group != nil && resolved.Group.WorkerIndex > 0
	var leader *corev1.Pod
	if worker {
		leader = resolved.Group.Leader
	}
	if !runtimeCompiled(pod, worker, leader, plan.CachePaths[0].ContainerName) {
		// The update that makes the runtime ready brings the Pod back. A worker of a group comes
		// back when its leader becomes ready, and looks again in a while.
		if worker {
			return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
		}
		return ctrl.Result{}, nil
	}
	if session := capture.Status.ActiveSession; session != nil && !isTerminalCapture(capture) {
		// Another Pod captures. This one takes over if that capture fails.
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	claimed, err := claimCapture(ctx, r.Client, r.Reader, client.ObjectKeyFromObject(capture), pod, func(current *v1alpha1.KernelCacheCapture) (string, error) {
		reason, _, err := r.outdatedCapture(ctx, current, pod, plan)
		return reason, err
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	if claimed == nil {
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	return r.followCapture(ctx, pod, plan, claimed, cfg)
}

// mayCapture reports whether the Pod may capture: it has not captured yet, and the capture has no
// result yet, or its last session failed or found nothing new in another Pod, or its cache is
// outdated. A Pod captures once, so that the Pods of a revision whose captures fail or find
// nothing do not take turns. No Pod captures into a capture that is being deleted.
func mayCapture(capture *v1alpha1.KernelCacheCapture, pod *corev1.Pod, outdated bool) bool {
	if hasCaptureContainer(pod) || !capture.DeletionTimestamp.IsZero() {
		return false
	}
	if !isTerminalCapture(capture) || outdated {
		return true
	}
	return isReopenableCapture(capture) && !producedBy(capture, pod)
}

// outdatedCapture returns why the cache of a complete capture no longer serves the Pod, which
// then captures it again, or nothing. Either its KernelCache was deleted, or the Pod's plan
// captures a cache of another identity, such as after an upgrade that counts more of a runtime's
// settings: the Pods of the revision look for that identity, and no cache has it. It reports wait
// while the KernelCache or the capture itself is being deleted, since that deletes its image, which
// capturing again may push anew.
func (r *KernelCacheCaptureControllerReconciler) outdatedCapture(ctx context.Context, capture *v1alpha1.KernelCacheCapture, pod *corev1.Pod, plan captureconfig.Plan) (string, bool, error) {
	if !capture.DeletionTimestamp.IsZero() {
		return "", true, nil
	}
	artifact := capture.Status.Artifact
	if capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] != "true" ||
		capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseComplete || artifact == nil || len(plan.CachePaths) == 0 {
		return "", false, nil
	}
	if ref := capture.Status.KernelCacheRef; ref != nil {
		kernelCache := &v1alpha1.KernelCache{}
		err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}, kernelCache)
		switch {
		case apierrors.IsNotFound(err):
			return fmt.Sprintf("KernelCache %s was deleted", ref.Name), false, nil
		case err != nil:
			return "", false, err
		case kernelCache.DeletionTimestamp != nil:
			return "", true, nil
		}
	}
	if !planFits(capture, pod, plan) {
		return fmt.Sprintf("the cache that Pod %s captured does not fit it", failedCapturePod(capture)), false, nil
	}
	return "", false, nil
}

// planFits reports whether a complete capture's artifact has the identity of the cache that a
// Pod's plan captures. A Pod whose identity cannot be built captures nothing that another Pod could
// find, so its plan fits any.
func planFits(capture *v1alpha1.KernelCacheCapture, pod *corev1.Pod, plan captureconfig.Plan) bool {
	container := findContainer(pod.Spec.Containers, plan.CachePaths[0].ContainerName)
	if container == nil {
		return true
	}
	identity, err := plan.RuntimeInfo.Identity(capture.Namespace, capture.Spec.SourceRef.Kind, capture.Spec.SourceRef.Name, container, capture.Spec.Group)
	return err != nil || identity.Footprints == capture.Status.Artifact.Identity.Footprints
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
			return ctrl.Result{}, r.recordCaptureResult(ctx, pod, capture, plan, failedCaptureResult(fmt.Sprintf("cannot capture in Pod %s: %s", pod.Name, err)))
		}
		if cfg.Registry.Auth.GivesAccess() {
			result, err := r.issueRegistryAccess(ctx, pod, capture, cfg)
			if noLogin := (*registryauth.NoLoginError)(nil); errors.As(err, &noLogin) {
				return ctrl.Result{}, r.recordCaptureResult(ctx, pod, capture, plan, failedCaptureResult(noLogin.Error()))
			}
			if err != nil || result.RequeueAfter > 0 {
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
				return ctrl.Result{}, r.recordCaptureResult(ctx, pod, capture, plan, result)
			}
			return ctrl.Result{}, err
		}
		ctrl.LoggerFrom(ctx).Info("Started the kernel cache capture", "pod", pod.Name, "capture", capture.Name, "container", name)
		return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
	}
	if result, done := captureContainerResult(pod, session.ID, startedAt, time.Now()); done {
		return ctrl.Result{}, r.recordCaptureResult(ctx, pod, capture, plan, result)
	}
	// Only a token expires while the Pod captures.
	if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		if result, err := r.issueRegistryAccess(ctx, pod, capture, cfg); err != nil || result.RequeueAfter > 0 {
			return result, err
		}
	}
	return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
}

// issueRegistryAccess creates or renews the Secret that gives the Pod's capture container its
// registry token or login. The kubelet updates the Pod's registry access volume from it.
func (r *KernelCacheCaptureControllerReconciler) issueRegistryAccess(ctx context.Context, pod *corev1.Pod, capture *v1alpha1.KernelCacheCapture, cfg *kernelcacheconfig.KernelCacheConfig) (ctrl.Result, error) {
	if r.Clientset == nil {
		return ctrl.Result{}, errors.New("kernelcache registry access requires a Kubernetes clientset")
	}
	if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		if err := r.ensureTokenRequesterBinding(ctx, pod.Namespace); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensurePusherIdentityForCapture(ctx, capture, cfg.Registry); err != nil {
			return ctrl.Result{}, err
		}
	}
	if _, err := (&registryauth.Credentials{Client: r.Clientset, Reader: r.Reader}).IssueForCapture(ctx, pod, capture.Name, cfg.Registry); err != nil {
		if apierrors.IsNotFound(err) || apierrors.IsGone(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{RequeueAfter: 10 * time.Second}, fmt.Errorf("issue capture registry access: %w", err)
	}
	return ctrl.Result{}, nil
}

// recordCaptureResult records the result of the capture's session. The capture reconciler
// completes the capture from it.
func (r *KernelCacheCaptureControllerReconciler) recordCaptureResult(ctx context.Context, pod *corev1.Pod, capture *v1alpha1.KernelCacheCapture, plan captureconfig.Plan, result map[string]string) error {
	session := *capture.Status.ActiveSession
	recorded := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCacheCapture{}
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(capture), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		active := current.Status.ActiveSession
		if active == nil || active.ID != session.ID || isTerminalCapture(current) ||
			current.Status.RuntimeResult[runtimeResultStateKey] != runtimeResultCapturingState {
			return nil
		}
		status, err := captureResultStatus(result, plan, active, current.Status.RuntimeResult)
		if err != nil {
			return err
		}
		current.Status.RuntimeResult = status
		if err := r.Status().Update(ctx, current); err != nil {
			return err
		}
		recorded = true
		return nil
	})
	if recorded {
		r.recordCaptureEvent(pod, capture, result)
	}
	return err
}

// recordCaptureEvent tells the owner of the Pod what came of its capture: which kernels the next
// Pods start with, or why they compile them again.
func (r *KernelCacheCaptureControllerReconciler) recordCaptureEvent(pod *corev1.Pod, capture *v1alpha1.KernelCacheCapture, result map[string]string) {
	if r.Recorder == nil {
		return
	}
	message := result[runtimeResultMessageKey]
	if len(message) > maxIgnoredEventMessageLength {
		message = message[:maxIgnoredEventMessageLength] + "..."
	}
	switch result[runtimeResultStateKey] {
	case runtimeResultSucceededState:
		// vLLM's compiled models are no compiled files of a library.
		kernels := "vLLM's compiled models"
		if libraries := result[runtimeResultKernelsKey]; libraries != "" {
			kernels = "compiled files of " + libraries
		}
		r.Recorder.Eventf(pod, capture, corev1.EventTypeNormal, "KernelCacheCaptured", "CaptureKernelCache",
			"KernelCacheCapture %s has what the runtime compiled: %s", capture.Name, kernels)
	case runtimeResultUnchangedState:
		// Only a Pod that loaded no cache captures, so it compiled its kernels, and not where the
		// capture looks.
		r.Recorder.Eventf(pod, capture, corev1.EventTypeWarning, "KernelCacheNotCaptured", "CaptureKernelCache",
			"KernelCacheCapture %s found nothing, so the next Pods compile their kernels again: %s", capture.Name, message)
	case runtimeResultFailedState:
		r.Recorder.Eventf(pod, capture, corev1.EventTypeWarning, "KernelCacheCaptureFailed", "CaptureKernelCache",
			"KernelCacheCapture %s failed, so the next Pods compile their kernels again: %s", capture.Name, message)
	}
}

// ensureCaptureForPod returns the name of the capture for the Pod's revision, place in its group
// and GPU model, and creates it when there is none. It returns no name when the Pod cannot capture.
func (r *KernelCacheCaptureControllerReconciler) ensureCaptureForPod(ctx context.Context, pod *corev1.Pod, resolved *workload.Workload, cfg *kernelcacheconfig.KernelCacheConfig, plan captureconfig.Plan, target gpumodel.Target) (string, error) {
	if resolved == nil {
		return "", errors.New("capture Pod has no resolved workload")
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	// The capture goes with the revision of its workload, but never blocks its deletion.
	ownerRef := resolved.CaptureOwner
	name := constants.KernelCacheCaptureRevisionName(resolved.Name, resolved.CaptureID(), target.Name())
	if resolved.RevisionID == "" || name == "" {
		return "", nil
	}
	usable := func(capture *v1alpha1.KernelCacheCapture) (string, error) {
		if !capture.DeletionTimestamp.IsZero() {
			// It goes with an earlier workload of the same name. The Pod waits, and gets its own.
			return name, nil
		}
		if fits, err := r.existingCaptureFits(ctx, capture, pod.Namespace, resolved, &ownerRef); err != nil || !fits {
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
				ownerRef,
			},
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef:   v1alpha1.KernelCacheSourceRef{Kind: resolved.Kind, Name: resolved.Name},
			GPUModel:    target.GPUModel,
			CPUModel:    target.CPUModel,
			Group:       captureGroup(resolved),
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
func (r *KernelCacheCaptureControllerReconciler) existingCaptureFits(ctx context.Context, capture *v1alpha1.KernelCacheCapture, namespace string, resolved *workload.Workload, ownerRef *metav1.OwnerReference) (bool, error) {
	sourceMatches := captureSourceMatches(capture, namespace, resolved)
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
		message = fmt.Sprintf("the capture belongs to another workload than %s %s, so no Pod captures into it; delete it, and the next Pod of the revision captures", resolved.Kind, resolved.Name)
	}
	if r.Recorder != nil {
		r.Recorder.Eventf(capture, nil, corev1.EventTypeWarning, "CaptureNotUsed", "AdmitCapturePod", "%s", message)
	}
	return false, nil
}

func captureSourceMatches(capture *v1alpha1.KernelCacheCapture, namespace string, resolved *workload.Workload) bool {
	if capture == nil || resolved == nil {
		return false
	}
	ref := capture.Spec.SourceRef
	return ref.Kind == resolved.Kind &&
		ref.Name == resolved.Name &&
		capture.Namespace == namespace &&
		reflect.DeepEqual(capture.Spec.Group, captureGroup(resolved))
}

// captureGroup returns the place in its group that a capture of the workload's Pod is for.
func captureGroup(resolved *workload.Workload) *v1alpha1.KernelCacheCaptureGroup {
	if resolved.Group == nil {
		return nil
	}
	return &v1alpha1.KernelCacheCaptureGroup{Size: resolved.Group.Size, WorkerIndex: resolved.Group.WorkerIndex}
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
	return ok && kernelcacheutil.OptedIn(deployment.Spec.Template.Annotations)
}

// captureEnabled reports whether the Pods of an opted-in Deployment may capture.
func captureEnabled(deployment *appsv1.Deployment, cfg *kernelcacheconfig.KernelCacheConfig) bool {
	if deployment.GetDeletionTimestamp() != nil || !kernelCacheDeployment(deployment) {
		return false
	}
	wanted, _ := kernelcacheutil.CaptureWanted(deployment.Spec.Template.Annotations, cfg.DefaultSidecarInjection)
	return wanted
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
	leaderWorkerSets, err := listLeaderWorkerSets(ctx, r.Reader, client.InNamespace(ns))
	if err != nil {
		return false, err
	}
	for i := range leaderWorkerSets {
		if leaderWorkerSetCaptureEnabled(&leaderWorkerSets[i], cfg) {
			return true, nil
		}
	}
	return false, nil
}

// listLeaderWorkerSets lists LeaderWorkerSets from the API server, and none when LWS is not
// installed.
func listLeaderWorkerSets(ctx context.Context, reader client.Reader, options ...client.ListOption) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(workload.LeaderWorkerSetGVK.GroupVersion().WithKind(workload.LeaderWorkerSetGVK.Kind + "List"))
	if err := reader.List(ctx, list, options...); err != nil {
		if meta.IsNoMatchError(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return list.Items, nil
}

// leaderWorkerSetTemplateAnnotations returns the annotations of the Pod templates of a
// LeaderWorkerSet: of its leaders, when they have a template of their own, and of its workers.
func leaderWorkerSetTemplateAnnotations(object client.Object) []map[string]string {
	leaderWorkerSet, ok := object.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	var templates []map[string]string
	for _, template := range []string{"leaderTemplate", "workerTemplate"} {
		annotations, found, err := unstructured.NestedStringMap(leaderWorkerSet.Object, "spec", "leaderWorkerTemplate", template, "metadata", "annotations")
		if found && err == nil {
			templates = append(templates, annotations)
		}
	}
	return templates
}

// kernelCacheLeaderWorkerSet reports whether Pods of a LeaderWorkerSet opt into the kernel cache.
func kernelCacheLeaderWorkerSet(object client.Object) bool {
	for _, annotations := range leaderWorkerSetTemplateAnnotations(object) {
		if kernelcacheutil.OptedIn(annotations) {
			return true
		}
	}
	return false
}

// leaderWorkerSetCaptureEnabled reports whether Pods of an opted-in LeaderWorkerSet may capture.
func leaderWorkerSetCaptureEnabled(object client.Object, cfg *kernelcacheconfig.KernelCacheConfig) bool {
	if object.GetDeletionTimestamp() != nil {
		return false
	}
	for _, annotations := range leaderWorkerSetTemplateAnnotations(object) {
		if wanted, _ := kernelcacheutil.CaptureWanted(annotations, cfg.DefaultSidecarInjection); wanted && kernelcacheutil.OptedIn(annotations) {
			return true
		}
	}
	return false
}

// leaderWorkerSetServed reports whether the API server serves LeaderWorkerSets, which the
// controller then watches. A cluster that installs LWS later needs the controller restarted
// for it: until then the controller notices LeaderWorkerSets through their Pods.
func leaderWorkerSetServed(mgr ctrl.Manager) bool {
	_, err := mgr.GetRESTMapper().RESTMapping(workload.LeaderWorkerSetGVK.GroupKind(), workload.LeaderWorkerSetGVK.Version)
	return err == nil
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
		}), builder.WithPredicates(capturePodEvents)).
		// The workers of a group capture once their leader is ready.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			return groupWorkerRequests(ctx, r.Client, obj)
		}), builder.WithPredicates(groupLeaderStatusChanged()))
	if leaderWorkerSetServed(mgr) {
		leaderWorkerSet := &unstructured.Unstructured{}
		leaderWorkerSet.SetGroupVersionKind(workload.LeaderWorkerSetGVK)
		b = b.Watches(leaderWorkerSet, &handler.EnqueueRequestForObject{}, builder.WithPredicates(optInPredicate(kernelCacheLeaderWorkerSet)))
	} else {
		mgr.GetLogger().Info("LeaderWorkerSets are not served; the kernel cache controller does not watch them")
	}
	return b.Complete(r)
}

// kernelCacheDeploymentPredicate passes events for Deployments whose Pods opt into the kernel
// cache, including an update that removes the opt-in.
func kernelCacheDeploymentPredicate() predicate.Funcs {
	return optInPredicate(kernelCacheDeployment)
}

// optInPredicate passes events for workloads whose Pods opt into the kernel cache, including an
// update that removes the opt-in.
func optInPredicate(optedIn func(client.Object) bool) predicate.Funcs {
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return optedIn(e.Object) },
		DeleteFunc:  func(e event.DeleteEvent) bool { return optedIn(e.Object) },
		GenericFunc: func(e event.GenericEvent) bool { return optedIn(e.Object) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			return optedIn(e.ObjectOld) || optedIn(e.ObjectNew)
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
	leaderWorkerSets, err := listLeaderWorkerSets(ctx, r.Reader, client.InNamespace(obj.GetNamespace()))
	if err != nil {
		return requests
	}
	for index := range leaderWorkerSets {
		if kernelCacheLeaderWorkerSet(&leaderWorkerSets[index]) {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&leaderWorkerSets[index])})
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
	leaderWorkerSets, err := listLeaderWorkerSets(ctx, r.Reader)
	if err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "List capture identity workloads")
	}
	for index := range leaderWorkerSets {
		if kernelCacheLeaderWorkerSet(&leaderWorkerSets[index]) {
			namespaces[leaderWorkerSets[index].GetNamespace()] = struct{}{}
		}
	}
	requests := make([]reconcile.Request, 0, len(namespaces))
	for ns := range namespaces {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKey{Namespace: ns, Name: "capture-config"}})
	}
	return requests
}
