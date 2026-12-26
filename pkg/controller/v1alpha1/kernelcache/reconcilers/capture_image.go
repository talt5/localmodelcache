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
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// holdsImage reports whether a capture pushed an image that no KernelCache stands for, such as while
// its node group does not exist or its image cannot be signed. The image goes with the capture then.
func holdsImage(capture *v1alpha1.KernelCacheCapture) bool {
	return capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey] == "true" &&
		capture.Status.Phase == v1alpha1.KernelCacheCapturePhaseComplete &&
		capture.Status.KernelCacheRef == nil && capture.Status.RuntimeResult[runtimeResultImageReferenceKey] != ""
}

// reconcileImageFinalizer adds the image finalizer to a capture that holds its image, when the registry
// policy deletes images, and removes it once a KernelCache has the image.
func (r *KernelCacheCaptureReconciler) reconcileImageFinalizer(ctx context.Context, capture *v1alpha1.KernelCacheCapture, config *kernelcacheconfig.KernelCacheConfig) error {
	want := holdsImage(capture) && config.Registry.ImagePolicy == kernelcacheconfig.KernelCacheRegistryImagePolicyDelete
	if want == controllerutil.ContainsFinalizer(capture, constants.KernelCacheImageFinalizer) {
		return nil
	}
	base := capture.DeepCopy()
	if want {
		controllerutil.AddFinalizer(capture, constants.KernelCacheImageFinalizer)
	} else {
		controllerutil.RemoveFinalizer(capture, constants.KernelCacheImageFinalizer)
	}
	return client.IgnoreNotFound(r.Patch(ctx, capture, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

// finalizeCapture deletes the image of a capture that is being deleted and never got a KernelCache,
// then lets the capture go.
func (r *KernelCacheCaptureReconciler) finalizeCapture(ctx context.Context, capture *v1alpha1.KernelCacheCapture) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(capture, constants.KernelCacheImageFinalizer) {
		return ctrl.Result{}, nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	images := &imageDeleter{Client: r.Client, reader: reader, recorder: r.Recorder, log: ctrl.LoggerFrom(ctx)}
	// The client's cache can lag behind a KernelCache that was just made from the capture. It deletes
	// the image when it goes.
	current := &v1alpha1.KernelCacheCapture{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(capture), current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !holdsImage(current) {
		return ctrl.Result{}, images.release(ctx, current)
	}
	err := reader.Get(ctx, client.ObjectKey{Namespace: current.Namespace, Name: capturedKernelCacheName(current)}, &v1alpha1.KernelCache{})
	if err == nil {
		return ctrl.Result{}, images.release(ctx, current)
	}
	if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}
	return images.finalize(ctx, current, "KernelCacheCapture", current.Status.RuntimeResult[runtimeResultImageReferenceKey])
}

// soonest returns the shorter of two delays, of which zero means none.
func soonest(a, b time.Duration) time.Duration {
	if a == 0 || (b != 0 && b < a) {
		return b
	}
	return a
}

// allCaptureSources returns the workloads of all captures, since the settings apply to all of them.
func (r *KernelCacheCaptureReconciler) allCaptureSources(ctx context.Context, _ client.Object) []reconcile.Request {
	captures := &v1alpha1.KernelCacheCaptureList{}
	if err := r.List(ctx, captures); err != nil {
		return nil
	}
	requests := make([][]reconcile.Request, 0, len(captures.Items))
	for index := range captures.Items {
		requests = append(requests, r.captureSourceRequests(ctx, &captures.Items[index]))
	}
	return mergeReconcileRequests(requests...)
}
