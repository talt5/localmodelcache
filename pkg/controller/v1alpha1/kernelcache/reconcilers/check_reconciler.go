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
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	// checkContainerName is the container that checks whether the runtime of a Pod used the cache
	// that the linker loaded. A Pod is checked once.
	checkContainerName = "kernel-cache-check"
	// The check container mounts the runtime's cache folder and the cache that the linker loaded.
	checkCacheRoot  = "/workspace/cache"
	checkSourceRoot = "/workspace/source"
	// checkUsedState is the result of a check that found nothing that the runtime compiled again,
	// checkIgnoredState of one that did, and checkFailedState of one that could not tell.
	checkUsedState    = "Used"
	checkIgnoredState = "Ignored"
	checkFailedState  = "Failed"
)

// KernelCacheCheckReconciler adds the check container to a Pod whose linker loaded a cache, once
// its runtime is ready: vLLM is ready after it compiled or loaded its kernels. The check lists the
// compile folders and the compiled files that the runtime made and the cache lacks, and the
// KernelCacheReconciler reports them. A cache that the runtime ignores does not fit it, and the Pod
// started as slowly as without. The KernelCacheLinkerReconciler reports a cache that was used.
type KernelCacheCheckReconciler struct {
	client.Client
	// Reader reads Pods from the API server, so that the update of the ephemeral containers of one
	// carries its latest version.
	Reader client.Reader
}

func (r *KernelCacheCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	pod := &corev1.Pod{}
	if err := r.Reader.Get(ctx, req.NamespacedName, pod); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	cache, found := loadedCacheCheck(pod)
	if !found || pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed ||
		hasEphemeralContainer(pod, checkContainerName) {
		return ctrl.Result{}, nil
	}
	worker := isGroupWorker(pod)
	var leader *corev1.Pod
	if worker {
		var err error
		if leader, err = groupLeader(ctx, r.Reader, pod); err != nil {
			return ctrl.Result{}, err
		}
	}
	if !runtimeCompiled(pod, worker, leader, cache.ContainerName) {
		// The update that makes the runtime ready brings the Pod back. A worker of a group comes
		// back when its leader becomes ready, and looks again in a while.
		if worker {
			return ctrl.Result{RequeueAfter: captureCheckInterval}, nil
		}
		return ctrl.Result{}, nil
	}
	cfg, err := kernelcacheconfig.Load(ctx, r.Reader)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !cfg.Enabled || cfg.MCVImage == "" {
		return ctrl.Result{}, nil
	}
	logger := ctrl.LoggerFrom(ctx).WithValues("pod", pod.Name)
	container, err := checkContainer(pod, cache, cfg)
	if err != nil {
		logger.Info("Cannot check whether the runtime used its kernel cache", "reason", err.Error())
		return ctrl.Result{}, nil
	}
	updated := pod.DeepCopy()
	updated.Spec.EphemeralContainers = append(updated.Spec.EphemeralContainers, container)
	if err := r.SubResource("ephemeralcontainers").Update(ctx, updated); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return ctrl.Result{}, nil
		case apierrors.IsConflict(err):
			return ctrl.Result{RequeueAfter: conflictRetryInterval}, nil
		case apierrors.IsForbidden(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err):
			// The platform refuses the container, such as by its security policy. The Pod runs
			// as it does, unchecked.
			logger.Info("Kubernetes refused the kernel cache check container", "reason", err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	logger.Info("Started the kernel cache check", "kernelCache", cache.KernelCache)
	return ctrl.Result{}, nil
}

// loadedCacheCheck returns the check settings of the cache that the Pod's linker loaded.
func loadedCacheCheck(pod *corev1.Pod) (captureconfig.CheckCache, bool) {
	check, found, err := captureconfig.CheckOf(pod)
	if err != nil || !found {
		return captureconfig.CheckCache{}, false
	}
	decision, _ := gpumodel.DecisionOf(pod)
	if decision == nil || decision.KernelCache == "" {
		return captureconfig.CheckCache{}, false
	}
	return check.Cache(decision.KernelCache)
}

// checkContainer returns the container that checks whether the runtime of the Pod used the cache.
// It reads the runtime's cache folder, as the runtime's user, and the cache, writes its result to
// its termination message and exits. It needs no registry.
func checkContainer(pod *corev1.Pod, cache captureconfig.CheckCache, cfg *kernelcacheconfig.KernelCacheConfig) (corev1.EphemeralContainer, error) {
	runtime := findContainer(pod.Spec.Containers, cache.ContainerName)
	if runtime == nil {
		return corev1.EphemeralContainer{}, fmt.Errorf("the Pod has no container %q", cache.ContainerName)
	}
	for _, volume := range []string{cache.CacheVolume.Name, cache.Volume} {
		if !podHasVolume(pod, volume) {
			return corev1.EphemeralContainer{}, fmt.Errorf("the Pod has no volume %q", volume)
		}
	}
	value, err := json.Marshal(captureconfig.CheckConfig{
		Version:   captureconfig.CheckConfigVersion,
		CacheDir:  path.Join(checkCacheRoot, cache.CacheVolume.SubPath),
		SourceDir: path.Join(checkSourceRoot, cache.Path),
	})
	if err != nil {
		return corev1.EphemeralContainer{}, err
	}
	container := corev1.Container{
		Name:            checkContainerName,
		Image:           cfg.MCVImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Env: []corev1.EnvVar{
			{Name: captureconfig.CheckModeEnv, Value: "true"},
			{Name: captureconfig.CheckConfigEnv, Value: string(value)},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: cache.CacheVolume.Name, MountPath: checkCacheRoot, ReadOnly: true},
			{Name: cache.Volume, MountPath: checkSourceRoot, ReadOnly: true},
		},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		SecurityContext:          runtimeReaderSecurityContext(pod, runtime),
	}
	return corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon(container)}, nil
}

// checkResult is what the check container of a Pod wrote when it ended.
type checkResult struct {
	State   string `json:"state"`
	Message string `json:"message"`
}

// podCheckResult returns the result of the Pod's check, and when it ended, once its container
// ended. A result that cannot be read is not one.
func podCheckResult(pod *corev1.Pod) (checkResult, metav1.Time, bool) {
	for _, status := range pod.Status.EphemeralContainerStatuses {
		if status.Name != checkContainerName || status.State.Terminated == nil {
			continue
		}
		var result checkResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(status.State.Terminated.Message)), &result); err != nil || result.State == "" {
			return checkResult{}, metav1.Time{}, false
		}
		return result, status.State.Terminated.FinishedAt, true
	}
	return checkResult{}, metav1.Time{}, false
}

// checkFinished reports whether the check of a Pod ended with this update.
func checkFinished(oldPod, newPod *corev1.Pod) bool {
	_, _, before := podCheckResult(oldPod)
	_, _, after := podCheckResult(newPod)
	return after && !before
}

func (r *KernelCacheCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil {
		return errors.New("the kernel cache check needs an API reader")
	}
	checkPodEvents := predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && needsCheck(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			pod, ok := e.ObjectNew.(*corev1.Pod)
			old, oldOK := e.ObjectOld.(*corev1.Pod)
			return ok && oldOK && needsCheck(pod) && !reflect.DeepEqual(old.Status, pod.Status)
		},
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
	return ctrl.NewControllerManagedBy(mgr).Named("kernelcache-check").
		For(&corev1.Pod{}, builder.WithPredicates(checkPodEvents)).
		// The workers of a group are checked once their leader is ready.
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, obj client.Object) []reconcile.Request {
			return groupWorkerRequests(ctx, r.Client, obj)
		}), builder.WithPredicates(groupLeaderStatusChanged())).
		Complete(r)
}

// needsCheck reports whether a Pod loaded a cache and has not been checked.
func needsCheck(pod *corev1.Pod) bool {
	_, found := loadedCacheCheck(pod)
	return found && !hasEphemeralContainer(pod, checkContainerName)
}
