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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	kernelCacheNotLoadedEventReason   = "KernelCacheNotLoaded"
	kernelCacheUsedEventReason        = "KernelCacheUsed"
	kernelCacheCheckFailedEventReason = "KernelCacheCheckFailed"
)

// KernelCacheLinkerReconciler records an event on a Pod whose linker loaded none of the kernel
// caches that the Pod has, so that its owner learns why the Pod starts slowly, and on one whose
// runtime used the cache that its linker loaded. The KernelCacheReconciler reports a runtime that
// did not use it.
type KernelCacheLinkerReconciler struct {
	client.Client
	Recorder events.EventRecorder
}

func (r *KernelCacheLinkerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pod := &corev1.Pod{}
	if err := r.Get(ctx, req.NamespacedName, pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	decision, _ := gpumodel.DecisionOf(pod)
	if decision == nil {
		return ctrl.Result{}, nil
	}
	if result, _, checked := podCheckResult(pod); checked && decision.KernelCache != "" {
		r.recordCheck(pod, decision.KernelCache, result)
		return ctrl.Result{}, nil
	}
	if decision.Message == "" {
		return ctrl.Result{}, nil
	}
	// The first Pod on another GPU model is normal. A GPU that nobody can name needs attention.
	eventType := corev1.EventTypeNormal
	if !decision.Identified {
		eventType = corev1.EventTypeWarning
	}
	r.Recorder.Eventf(pod, nil, eventType, kernelCacheNotLoadedEventReason, "LoadKernelCache", "%s", decision.Message)
	return ctrl.Result{}, nil
}

// recordCheck tells the owner of a Pod that its runtime used the cache, and which kernels the cache
// has, or that the check could not tell.
func (r *KernelCacheLinkerReconciler) recordCheck(pod *corev1.Pod, kernelCache string, result checkResult) {
	message := result.Message
	if len(message) > maxIgnoredEventMessageLength {
		message = message[:maxIgnoredEventMessageLength] + "..."
	}
	switch result.State {
	case checkUsedState:
		r.Recorder.Eventf(pod, nil, corev1.EventTypeNormal, kernelCacheUsedEventReason, "CheckKernelCache",
			"The runtime started with KernelCache %s: %s", kernelCache, message)
	case checkFailedState:
		r.Recorder.Eventf(pod, nil, corev1.EventTypeWarning, kernelCacheCheckFailedEventReason, "CheckKernelCache",
			"Nothing tells whether the runtime used KernelCache %s: %s", kernelCache, message)
	}
}

func (r *KernelCacheLinkerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// Each Pod passes once when its linker ends and once when its check does, so each event is
	// recorded once.
	finished := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  linkerOrCheckFinished,
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).Named("kernelcache-linker").
		For(&corev1.Pod{}, builder.WithPredicates(finished)).
		Complete(r)
}

// linkerOrCheckFinished reports whether the linker of a Pod, or its check, finished with this update.
func linkerOrCheckFinished(e event.UpdateEvent) bool {
	oldPod, oldOK := e.ObjectOld.(*corev1.Pod)
	newPod, newOK := e.ObjectNew.(*corev1.Pod)
	return linkerFinished(e) || (oldOK && newOK && checkFinished(oldPod, newPod))
}

// linkerFinished reports whether the linker of a Pod finished with this update.
func linkerFinished(e event.UpdateEvent) bool {
	oldPod, oldOK := e.ObjectOld.(*corev1.Pod)
	newPod, newOK := e.ObjectNew.(*corev1.Pod)
	if !oldOK || !newOK {
		return false
	}
	_, before := gpumodel.DecisionOf(oldPod)
	_, after := gpumodel.DecisionOf(newPod)
	return after && !before
}
