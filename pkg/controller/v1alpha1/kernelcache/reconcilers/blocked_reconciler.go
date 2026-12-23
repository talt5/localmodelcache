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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/blocked"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
	"github.com/talt5/localmodelcache/pkg/utils"
)

const (
	kernelCacheBlockedPodEventReason = "KernelCacheBlockedPod"
	actionReplacePod                 = "ReplacePod"
	// blockedPodGracePeriod is how long the kernel cache may keep a Pod from starting. The kubelet
	// tries to pull an image about four times in it, so a registry that restarts costs no cache.
	blockedPodGracePeriod = time.Minute
)

// KernelCacheBlockedPodReconciler replaces the Pods that the kernel cache keeps from starting: it
// deletes them, and the webhook admits their replacements without the kernel cache. The volumes of a
// Pod cannot change, so a Pod whose cache image is gone would otherwise wait for good. Nothing is
// lost with such a Pod, since its runtime does not run. It also replaces the Pods whose runtime
// crashes at each start, once for each blocked.Pause: the kernel cache may be why.
//
// It runs in every replica of the controller, whether it leads or not: each of them admits Pods, and
// needs to know which revisions the kernel cache holds up.
type KernelCacheBlockedPodReconciler struct {
	client.Client
	// Reader reads a Pod from the API server before it is deleted.
	Reader   client.Reader
	Recorder events.EventRecorder
	Memory   *blocked.Memory

	// since is when each Pod that does not start was first seen like that. Only Reconcile uses it,
	// for one Pod at a time.
	since map[types.NamespacedName]blockedSince
	// now is replaced in tests.
	now func() time.Time
}

type blockedSince struct {
	uid types.UID
	at  time.Time
}

func (r *KernelCacheBlockedPodReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// A Pod that is gone by now existed as well.
	r.Memory.Created(req.NamespacedName)
	pod := &corev1.Pod{}
	if err := r.Get(ctx, req.NamespacedName, pod); err != nil {
		if apierrors.IsNotFound(err) {
			delete(r.since, req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		delete(r.since, req.NamespacedName)
		return ctrl.Result{}, nil
	}

	now := r.clock()
	reason, err := r.blockedReason(ctx, r.Client, pod, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if reason == "" && blocked.CrashReason(pod) != "" && pod.DeletionTimestamp == nil {
		// The kubelet gave the runtime its chances already.
		return ctrl.Result{}, r.replace(ctx, pod, now)
	}
	first, known := r.since[req.NamespacedName]
	if known && first.uid != pod.UID {
		// The Pods of a StatefulSet keep their names.
		known = false
		delete(r.since, req.NamespacedName)
	}
	if reason == "" {
		if known && blocked.Started(pod) {
			// It started after all.
			delete(r.since, req.NamespacedName)
			r.Memory.Release(blocked.KeyOf(pod))
		}
		if blocked.WaitsForLinker(pod) && pod.DeletionTimestamp == nil {
			// The status of the node can change without the Pod's.
			return ctrl.Result{RequeueAfter: blockedPodGracePeriod}, nil
		}
		return ctrl.Result{}, nil
	}

	// The next Pods of the revision go without the kernel cache from now on, also when somebody
	// else deletes this one.
	r.Memory.Hold(blocked.KeyOf(pod), reason)
	if pod.DeletionTimestamp != nil {
		return ctrl.Result{}, nil
	}
	if !known {
		first = blockedSince{uid: pod.UID, at: now}
		if r.since == nil {
			r.since = map[types.NamespacedName]blockedSince{}
		}
		r.since[req.NamespacedName] = first
	}
	if wait := blockedPodGracePeriod - now.Sub(first.at); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, nil
	}
	return ctrl.Result{}, r.replace(ctx, pod, now)
}

// blockedReason returns why the kernel cache keeps a Pod from starting, or nothing. A Pod whose
// linker has not started says nothing about it: the kubelet mounts its volumes first, and the Pod may
// wait for its model. If its node cannot get one of its caches, it does not start with it later either.
func (r *KernelCacheBlockedPodReconciler) blockedReason(ctx context.Context, reader client.Reader, pod *corev1.Pod, now time.Time) (string, error) {
	if reason := blocked.Reason(pod, now); reason != "" || !blocked.WaitsForLinker(pod) {
		return reason, nil
	}
	kernelCacheNode := &v1alpha1.KernelCacheNode{}
	if err := reader.Get(ctx, client.ObjectKey{Name: pod.Spec.NodeName}, kernelCacheNode); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	for _, ref := range constants.KernelCacheUsageRefs(pod.Annotations) {
		if info, found := kernelCacheNode.Status.CacheStatus[ref]; found {
			if problem := blocked.NodeProblem(info, now); problem != "" {
				return fmt.Sprintf("the node cannot get KernelCache %s: %s", ref, problem), nil
			}
		}
	}
	return "", nil
}

// replace deletes a Pod, if the API server agrees that it does not start, and tells its owner.
func (r *KernelCacheBlockedPodReconciler) replace(ctx context.Context, cached *corev1.Pod, now time.Time) error {
	pod := &corev1.Pod{}
	if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(cached), pod); err != nil {
		return client.IgnoreNotFound(err)
	}
	if pod.UID != cached.UID || pod.DeletionTimestamp != nil || metav1.GetControllerOf(pod) == nil {
		return nil
	}
	reason, err := r.blockedReason(ctx, r.Reader, pod, now)
	if err != nil {
		return err
	}
	if reason == "" {
		if reason = blocked.CrashReason(pod); reason == "" {
			return nil
		}
	}
	// Before the Pod is gone: its owner replaces it at once.
	r.Memory.Hold(blocked.KeyOf(pod), reason)
	var owner client.Object = pod
	// The leader of a Pod's group may be gone. Then the event is on the Pod.
	if resolved, err := workload.Resolve(ctx, r.Reader, pod); err == nil && resolved != nil {
		owner = resolved.Object(pod.Namespace)
	}
	// The version makes sure that the Pod has not started since.
	if err := r.Delete(ctx, pod, client.Preconditions{UID: &pod.UID, ResourceVersion: &pod.ResourceVersion}); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("replace Pod %s, which the kernel cache keeps from starting: %w", pod.Name, err)
	}
	note := utils.EventNote(fmt.Sprintf("Pod %s does not start with the kernel cache on node %s, and is replaced by one without it. The Pods of its revision start without the kernel cache for %s. Reason: %s",
		pod.Name, pod.Spec.NodeName, blocked.Pause, reason))
	ctrl.LoggerFrom(ctx).Info(note, "pod", pod.Name)
	r.Recorder.Eventf(owner, pod, corev1.EventTypeWarning, kernelCacheBlockedPodEventReason, utils.EventAction(actionReplacePod, note), "%s", note)
	return nil
}

func (r *KernelCacheBlockedPodReconciler) clock() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *KernelCacheBlockedPodReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil || r.Memory == nil {
		return errors.New("the controller of blocked Pods needs an API reader and a memory")
	}
	// The manager caches only the Pods that the kernel cache webhook handled.
	return ctrl.NewControllerManagedBy(mgr).Named("kernelcache-blocked-pod").
		For(&corev1.Pod{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: 1, NeedLeaderElection: ptr.To(false)}).
		Complete(r)
}
