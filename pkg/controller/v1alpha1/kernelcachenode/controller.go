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

// +kubebuilder:rbac:groups=local.cache.ai,resources=kernelcaches,verbs=get;list;watch
// +kubebuilder:rbac:groups=local.cache.ai,resources=kernelcachenodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=local.cache.ai,resources=kernelcachenodes/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=local.cache.ai,resources=kernelcachenodegroups,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch
// +kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
package kernelcachenode

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	kernelcachelabels "github.com/talt5/localmodelcache/pkg/kernelcache/labels"
	"github.com/talt5/localmodelcache/pkg/utils"
)

const (
	// Labels identify KernelCache prefetch Jobs and their target node.
	kernelCacheNameLabel      = kernelcachelabels.KernelCacheNameLabel
	kernelCacheNamespaceLabel = kernelcachelabels.KernelCacheNamespaceLabel
	kernelCacheNodeLabel      = kernelcachelabels.KernelCacheNodeLabel

	// Reconciliation and image validation intervals.
	defaultReconcileInterval = 5 * time.Minute
	cacheImageCheckInterval  = time.Hour
	// gpuDriverRetryInterval is how soon to look again on a node whose GPU driver is not loaded
	// yet, as after a boot.
	gpuDriverRetryInterval = time.Minute
	// prefetchCheckInterval is how soon to look again while the node gets a cache. A pull that fails
	// shows only in the prefetch Pod, which the agent does not watch.
	prefetchCheckInterval = 15 * time.Second
	missingImageMessage   = "OCI artifact is not present in Node.status.images"
	// kubeletDefaultNodeStatusMaxImages is the kubelet's default nodeStatusMaxImages.
	kubeletDefaultNodeStatusMaxImages = 50
	// nodeImagesDelay is how long the kubelet may take to list an image that it pulled. It looks at its
	// images every 30 seconds, and at what changed on the node every 10 seconds.
	nodeImagesDelay = 2 * time.Minute
)

// KernelCacheNodeReconciler reports cache preparation status for one node.
type KernelCacheNodeReconciler struct {
	client.Client
	Reader   client.Reader // Reads prefetch Pods outside the filtered manager cache.
	NodeName string
	Log      logr.Logger
	Recorder events.EventRecorder
	// DriverRoot is where the NVIDIA driver describes the node's GPUs, by default
	// gpumodel.DriverRoot.
	DriverRoot string
	// CPUInfo is where the kernel describes the node's CPUs, by default cpumodel.CPUInfo.
	CPUInfo string
}

// Main reconciliation loop.
func (r *KernelCacheNodeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if r.NodeName == "" {
		return ctrl.Result{}, errors.New("node name is required")
	}
	if req.Name != r.NodeName {
		return ctrl.Result{}, nil
	}

	kernelCacheNode := &v1alpha1.KernelCacheNode{}
	if err := r.Get(ctx, client.ObjectKey{Name: r.NodeName}, kernelCacheNode); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get KernelCacheNode %q: %w", r.NodeName, err)
	}

	config, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		r.recordErrorEvent(kernelCacheNode, "Reconcile", "ConfigError", err)
		return ctrl.Result{}, fmt.Errorf("load KernelCache configuration: %w", err)
	}
	if !config.Enabled {
		return ctrl.Result{}, nil
	}

	driverMissing, err := r.gpuDriverMissing(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}
	pulling, err := r.reconcileStatus(ctx, config, false)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			r.recordErrorEvent(kernelCacheNode, "Reconcile", "ReconcileError", err)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	interval := time.Duration(*config.ReconcileIntervalSeconds) * time.Second
	if driverMissing {
		interval = min(interval, gpuDriverRetryInterval)
	}
	if pulling {
		interval = min(interval, prefetchCheckInterval)
	}
	return ctrl.Result{RequeueAfter: interval}, nil
}

func (r *KernelCacheNodeReconciler) recordErrorEvent(node client.Object, action, reason string, err error) {
	if r.Recorder == nil {
		return
	}
	note := utils.EventNote(err.Error())
	r.Recorder.Eventf(node, nil, corev1.EventTypeWarning, reason, utils.EventAction(action, note), "%s", note)
}
