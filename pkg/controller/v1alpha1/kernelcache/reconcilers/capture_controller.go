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
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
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
	capturePod := &corev1.Pod{}
	isCapturePod := false
	gpuModel := ""
	var deployment *appsv1.Deployment
	var capture *v1alpha1.KernelCacheCapture
	if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: req.Name}, capturePod); err == nil {
		if capturePod.DeletionTimestamp != nil {
			return ctrl.Result{}, nil
		}
		_, found, configErr := captureConfigFromPod(capturePod)
		if configErr != nil {
			return ctrl.Result{}, configErr
		}
		if found {
			decision, _ := gpumodel.DecisionOf(capturePod)
			if decision == nil || !decision.Identified || decision.KernelCache != "" {
				// The linker has not finished, and its result brings the Pod back. Or the Pod
				// has nothing to capture: it loaded a cache, or nobody knows for which GPU model
				// its kernels are.
				return ctrl.Result{}, nil
			}
			gpuModel = decision.GPUModel
			deployment, err = workload.ResolveDeployment(ctx, r.Reader, capturePod)
			if apierrors.IsNotFound(err) {
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
			if err != nil {
				return ctrl.Result{}, err
			}
			if deployment == nil {
				return ctrl.Result{}, nil
			}
			isCapturePod = true
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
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
		bindings := map[string]string{
			reporter.TokenRequesterRole: reporter.TokenRequesterManagedLabel,
		}
		for name, managedLabel := range bindings {
			binding := &rbacv1.RoleBinding{}
			if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: name}, binding); err != nil {
				if apierrors.IsNotFound(err) {
					continue
				}
				return ctrl.Result{}, err
			}
			if binding.Labels[managedLabel] == "true" {
				if err := r.Delete(ctx, binding, client.Preconditions{UID: &binding.UID, ResourceVersion: &binding.ResourceVersion}); client.IgnoreNotFound(err) != nil {
					return ctrl.Result{}, err
				}
			}
		}
		return ctrl.Result{}, nil
	}
	if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
		if err := r.ensureControllerRegistryBindings(ctx, ns, cfg.Registry); err != nil {
			return ctrl.Result{}, err
		}
	} else if err := r.cleanupControllerRegistryBindings(ctx, ns); err != nil {
		return ctrl.Result{}, err
	}
	if isCapturePod {
		captureName, err := r.ensureCaptureForPod(ctx, capturePod, deployment, cfg, gpuModel)
		if err != nil {
			return ctrl.Result{}, err
		}
		if captureName == "" {
			return ctrl.Result{}, nil
		}
		capture = &v1alpha1.KernelCacheCapture{}
		if err := r.Reader.Get(ctx, client.ObjectKey{Namespace: ns, Name: captureName}, capture); err != nil {
			return ctrl.Result{}, err
		}
		if isTerminalCapture(capture) {
			if !isReopenableCapture(capture) || failedCapturePod(capture) == capturePod.Name {
				return ctrl.Result{}, nil
			}
			reopened, reopenErr := reopenCapture(ctx, r.Client, r.Reader, client.ObjectKeyFromObject(capture))
			if reopenErr != nil {
				return ctrl.Result{}, reopenErr
			}
			if reopened == nil {
				return ctrl.Result{}, nil
			}
			capture = reopened
		}
		// Reporter credentials use TokenRequest even when registry publishing
		// authentication is disabled. Ensure the static binding exists before
		// issuing the first reporter token.
		if err := r.ensureTokenRequesterBinding(ctx, ns); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.ensureReporterIdentityForCapture(ctx, capture); err != nil {
			return ctrl.Result{}, err
		}
		if r.Clientset == nil {
			return ctrl.Result{}, errors.New("kernelcache reporter access requires a Kubernetes clientset")
		}
		_, issueErr := (&reporter.Credentials{Client: r.Clientset}).IssueForCapture(ctx, capturePod, reporter.Target{
			CaptureName: capture.Name,
			TargetImage: capture.Spec.TargetImage,
		})
		if issueErr != nil {
			if apierrors.IsNotFound(issueErr) || apierrors.IsGone(issueErr) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{RequeueAfter: 10 * time.Second}, fmt.Errorf("issue capture reporter access: %w", issueErr)
		}
		if cfg.Registry.Auth.Type == kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken {
			if err := r.ensurePusherIdentityForCapture(ctx, capture, cfg.Registry); err != nil {
				return ctrl.Result{}, err
			}
			if _, err := (&registryauth.Credentials{Client: r.Clientset}).IssueForCapture(ctx, capturePod, capture.Name, cfg.Registry); err != nil {
				if apierrors.IsNotFound(err) || apierrors.IsGone(err) {
					return ctrl.Result{}, nil
				}
				return ctrl.Result{RequeueAfter: 10 * time.Second}, fmt.Errorf("issue capture registry access: %w", err)
			}
		}
	}
	if isCapturePod {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	return ctrl.Result{}, nil
}

// ensureCaptureForPod returns the name of the capture for the Pod's revision and GPU model, and
// creates it when there is none. It returns no name when the Pod cannot capture.
func (r *KernelCacheCaptureControllerReconciler) ensureCaptureForPod(ctx context.Context, pod *corev1.Pod, deployment *appsv1.Deployment, cfg *kernelcacheconfig.KernelCacheConfig, gpuModel string) (string, error) {
	captureConfig, found, err := captureConfigFromPod(pod)
	if err != nil {
		return "", err
	}
	if !found || captureConfig.Capture.Name == "" {
		return "", nil
	}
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
	// The webhook did not know the GPU model.
	if captureConfig.Capture.Name != constants.KernelCacheCaptureRevisionName(deployment.Name, revisionID, "") {
		return "", errors.New("capture Pod capture name does not match resolved workload revision")
	}
	name := constants.KernelCacheCaptureRevisionName(deployment.Name, revisionID, gpuModel)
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
	cachePaths := append([]v1alpha1.KernelCachePath(nil), captureConfig.CachePaths...)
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
			GPUModel:    gpuModel,
			TargetImage: constants.KernelCacheGPUTargetImage(captureConfig.TargetImage, gpuModel),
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

func captureConfigFromPod(pod *corev1.Pod) (captureconfig.CaptureConfig, bool, error) {
	for _, container := range pod.Spec.Containers {
		if container.Name != "mcv" {
			continue
		}
		envs := make(map[string]string, len(container.Env))
		for _, env := range container.Env {
			envs[env.Name] = env.Value
		}
		value := envs[captureconfig.CaptureConfigEnv]
		if value == "" {
			return captureconfig.CaptureConfig{}, false, nil
		}
		config, err := captureconfig.ParseCaptureConfig(value)
		if err != nil {
			return captureconfig.CaptureConfig{}, true, err
		}
		return config, true, nil
	}
	return captureconfig.CaptureConfig{}, false, nil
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

func (r *KernelCacheCaptureControllerReconciler) ensureReporterIdentityForCapture(ctx context.Context, capture *v1alpha1.KernelCacheCapture) error {
	namespace := capture.Namespace
	serviceAccountName := reporter.ServiceAccountName(capture.Name)
	owner := captureOwnerReference(capture)
	if err := r.ensureManagedServiceAccountWithOwner(ctx, namespace, serviceAccountName, reporter.ManagedLabel, owner); err != nil {
		return err
	}
	roleName := reporter.RoleName(capture.Name)
	desiredRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: roleName, Namespace: namespace, Labels: map[string]string{reporter.ManagedLabel: "true"}, OwnerReferences: []metav1.OwnerReference{*owner}},
		Rules: []rbacv1.PolicyRule{
			{APIGroups: []string{"local.cache.ai"}, Resources: []string{"kernelcachecaptures"}, ResourceNames: []string{capture.Name}, Verbs: []string{"get"}},
			{APIGroups: []string{"local.cache.ai"}, Resources: []string{"kernelcachecaptures/status"}, ResourceNames: []string{capture.Name}, Verbs: []string{"get", "update"}},
		},
	}
	currentRole := &rbacv1.Role{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desiredRole), currentRole); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		if err := r.Create(ctx, desiredRole); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(desiredRole), currentRole); err != nil {
				return err
			}
		} else {
			currentRole = nil
		}
	}
	if currentRole != nil && currentRole.Labels[reporter.ManagedLabel] != "true" {
		return fmt.Errorf("reserved Role %s/%s already exists and is not managed by kernelcache", namespace, roleName)
	}
	if currentRole != nil {
		currentOwner := metav1.GetControllerOf(currentRole)
		if currentOwner == nil || currentOwner.UID != owner.UID {
			return fmt.Errorf("reserved Role %s/%s has a different owner", namespace, roleName)
		}
		if !reflect.DeepEqual(currentRole.Rules, desiredRole.Rules) {
			base := currentRole.DeepCopy()
			currentRole.Rules = desiredRole.Rules
			if err := r.Patch(ctx, currentRole, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
		}
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: reporter.RoleBindingName(capture.Name), Namespace: namespace, Labels: map[string]string{reporter.ManagedLabel: "true"}, OwnerReferences: []metav1.OwnerReference{*owner}},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: roleName},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: serviceAccountName, Namespace: namespace}},
	}
	return r.ensureRoleBinding(ctx, binding, reporter.ManagedLabel)
}

func captureOwnerReference(capture *v1alpha1.KernelCacheCapture) *metav1.OwnerReference {
	owner := metav1.NewControllerRef(capture, v1alpha1.SchemeGroupVersion.WithKind("KernelCacheCapture"))
	blockOwnerDeletion := false
	owner.BlockOwnerDeletion = &blockOwnerDeletion
	return owner
}

func (r *KernelCacheCaptureControllerReconciler) ensureTokenRequesterBinding(ctx context.Context, namespace string) error {
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: reporter.TokenRequesterRole, Namespace: namespace},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: reporter.TokenRequesterRole},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: r.OperatorServiceAccount, Namespace: r.OperatorNamespace}},
	}
	return r.ensureRoleBinding(ctx, binding, reporter.TokenRequesterManagedLabel)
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

// captureEnabled reports whether the Pods of an opted-in Deployment get the capture sidecar.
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
	// Capture identities are bootstrapped once the linker of an MCV Pod has found its GPU model.
	// Later Pod updates must not recreate identities after terminal capture cleanup.
	capturePodEvents := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isMCVCapturePod(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			pod, ok := e.ObjectNew.(*corev1.Pod)
			return ok && isMCVCapturePod(pod) && linkerFinished(e)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	b := ctrl.NewControllerManagedBy(mgr).Named("kernelcache-capture").
		For(&appsv1.Deployment{}, builder.WithPredicates(kernelCacheDeploymentPredicate())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.captureConfigRequests), builder.WithPredicates(predicate.NewPredicateFuncs(isLocalModelConfigMap))).
		Watches(&rbacv1.RoleBinding{}, handler.EnqueueRequestsFromMapFunc(r.tokenRequesterBindingRequests), builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
			switch obj.GetName() {
			case reporter.TokenRequesterRole,
				registryauth.ControllerPushRoleBindingName,
				registryauth.ControllerPullRoleBindingName:
				return true
			default:
				return false
			}
		}))).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			pod, ok := obj.(*corev1.Pod)
			if !ok || !isMCVCapturePod(pod) {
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

func hasMCVContainer(pod *corev1.Pod) bool {
	for _, container := range pod.Spec.Containers {
		if container.Name == "mcv" {
			return true
		}
	}
	return false
}

func isMCVCapturePod(pod *corev1.Pod) bool {
	return pod != nil && pod.Labels[constants.KernelCacheWorkloadLabelKey] != "" && hasMCVContainer(pod)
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
