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
	"fmt"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
)

var (
	imageStreamGVK    = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStream"}
	imageStreamTagGVK = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStreamTag"}
)

const (
	// imageDeletionDeadline is how long after its deletion a KernelCache waits for a registry
	// that cannot be reached, or that fails, to delete its image.
	imageDeletionDeadline = 10 * time.Minute
	// imageDeletionRetryDelay is how soon a failed image deletion is tried again.
	imageDeletionRetryDelay = 30 * time.Second

	reasonImageDeleted        = "ImageDeleted"
	reasonImageRetained       = "ImageRetained"
	reasonImageDeletionFailed = "ImageDeletionFailed"
	actionDeleteImage         = "DeleteImage"
)

// capturedKernelCache reports whether the controller created a KernelCache from a capture, and
// so pushed its image. Only the controller sets the node group selection annotation.
func capturedKernelCache(kernelCache *v1alpha1.KernelCache) bool {
	_, ok := kernelCache.Annotations[constants.KernelCacheNodeGroupSelectionSourceAnnotationKey]
	return ok
}

// deletesImage reports whether deleting a KernelCache deletes its image from the registry.
func deletesImage(kernelCache *v1alpha1.KernelCache, config *kernelcacheconfig.KernelCacheConfig) bool {
	return capturedKernelCache(kernelCache) && config.Registry.ImagePolicy == kernelcacheconfig.KernelCacheRegistryImagePolicyDelete
}

// imageFinalizers returns the finalizers of a KernelCache that the controller creates from a capture.
func imageFinalizers(config *kernelcacheconfig.KernelCacheConfig) []string {
	if config.Registry.ImagePolicy != kernelcacheconfig.KernelCacheRegistryImagePolicyDelete {
		return nil
	}
	return []string{constants.KernelCacheImageFinalizer}
}

// reconcileImageFinalizer adds the image finalizer to a captured KernelCache whose image the
// registry policy deletes, as to one captured before the policy existed, and removes it when the
// policy retains images.
func (r *KernelCacheReconciler) reconcileImageFinalizer(ctx context.Context, kernelCache *v1alpha1.KernelCache, config *kernelcacheconfig.KernelCacheConfig) error {
	want := deletesImage(kernelCache, config)
	if want == controllerutil.ContainsFinalizer(kernelCache, constants.KernelCacheImageFinalizer) {
		return nil
	}
	base := kernelCache.DeepCopy()
	if want {
		controllerutil.AddFinalizer(kernelCache, constants.KernelCacheImageFinalizer)
	} else {
		controllerutil.RemoveFinalizer(kernelCache, constants.KernelCacheImageFinalizer)
	}
	return r.Patch(ctx, kernelCache, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// finalizeKernelCache deletes the image and signature of a captured KernelCache that is being
// deleted, then lets the KernelCache go. It keeps an image that another KernelCache uses. It
// retries a registry that cannot be reached, or that fails, until imageDeletionDeadline after
// the deletion, and gives up at once on a refusal; then a Warning event names the image to
// delete by hand.
func (r *KernelCacheReconciler) finalizeKernelCache(ctx context.Context, kernelCache *v1alpha1.KernelCache) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(kernelCache, constants.KernelCacheImageFinalizer) {
		return ctrl.Result{}, nil
	}
	image := kernelCache.Spec.Artifact.ImageReference
	err := r.deleteKernelCacheImage(ctx, kernelCache)
	if err == nil {
		return ctrl.Result{}, r.releaseKernelCache(ctx, kernelCache)
	}
	if left := imageDeletionDeadline - time.Since(kernelCache.DeletionTimestamp.Time); left > 0 && !registry.IsPermanentDeleteError(err) {
		r.Log.Info("Cannot delete the image of a deleted KernelCache yet", "kernelCache", client.ObjectKeyFromObject(kernelCache),
			"image", image, "error", err.Error())
		return ctrl.Result{RequeueAfter: min(imageDeletionRetryDelay, left)}, nil
	}
	// A namespace that is being deleted takes no new events.
	r.Log.Error(err, "Did not delete the image of a deleted KernelCache and its signature from the registry; delete them by hand",
		"kernelCache", client.ObjectKeyFromObject(kernelCache), "image", image)
	r.recordEvent(kernelCache, corev1.EventTypeWarning, reasonImageDeletionFailed,
		"Did not delete image %s and its signature from the registry; delete them by hand: %v", image, err)
	return ctrl.Result{}, r.releaseKernelCache(ctx, kernelCache)
}

// deleteKernelCacheImage deletes the image of a KernelCache, unless the policy retains it or
// something else uses it, and records which.
func (r *KernelCacheReconciler) deleteKernelCacheImage(ctx context.Context, kernelCache *v1alpha1.KernelCache) error {
	image := kernelCache.Spec.Artifact.ImageReference
	config, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		return err
	}
	if config.Registry.ImagePolicy != kernelcacheconfig.KernelCacheRegistryImagePolicyDelete {
		return nil
	}
	user, err := r.otherImageUser(ctx, kernelCache)
	if err != nil {
		return err
	}
	if user != "" {
		r.recordEvent(kernelCache, corev1.EventTypeNormal, reasonImageRetained,
			"Kept image %s in the registry, since %s uses it too", image, user)
		return nil
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	inImageStream, err := r.deleteImageStreamTags(ctx, reader, image, config.Registry)
	if err != nil {
		return err
	}
	if !inImageStream {
		if err := registry.DeleteControllerImage(ctx, reader, kernelCache.Namespace, config.Registry, image); err != nil {
			return err
		}
	}
	r.recordEvent(kernelCache, corev1.EventTypeNormal, reasonImageDeleted, "Deleted image %s and its signature from the registry", image)
	return nil
}

// deleteImageStreamTags deletes, from an OpenShift image stream, the tags of an image and of its
// signature, since the registry of OpenShift deletes no image by digest. The image pruner of
// the cluster then frees them. It reports false when the image is not in an image stream of this
// cluster that the configured registry serves.
func (r *KernelCacheReconciler) deleteImageStreamTags(ctx context.Context, reader client.Reader, imageRef string, config kernelcacheconfig.KernelCacheRegistryConfig) (bool, error) {
	nameOptions := []name.Option{}
	if config.Insecure {
		nameOptions = append(nameOptions, name.Insecure)
	}
	// DeleteControllerImage reports a reference that does not parse.
	image, parseErr := name.NewDigest(imageRef, nameOptions...)
	if parsed := parseErr == nil; !parsed || config.Endpoint == "" || !strings.EqualFold(image.Context().RegistryStr(), config.Endpoint) {
		return false, nil
	}
	namespace, streamName, ok := strings.Cut(image.Context().RepositoryStr(), "/")
	if !ok || strings.Contains(streamName, "/") {
		return false, nil
	}
	stream := &unstructured.Unstructured{}
	stream.SetGroupVersionKind(imageStreamGVK)
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: streamName}, stream); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		if apierrors.IsNotFound(err) {
			// The stream went before, for example with its namespace, and its images with it.
			return servesImageStreams(config.Endpoint), nil
		}
		return false, imageStreamError(err)
	}
	repository, _, _ := unstructured.NestedString(stream.Object, "status", "dockerImageRepository")
	if !strings.EqualFold(repository, image.Context().Name()) {
		return false, nil
	}

	signature, err := ociremote.SignatureTag(image)
	if err != nil {
		return true, registry.PermanentDeleteError(err)
	}
	tags := []string{signature.TagStr()}
	statusTags, _, _ := unstructured.NestedSlice(stream.Object, "status", "tags")
	for _, statusTag := range statusTags {
		entry, _ := statusTag.(map[string]any)
		tag, _, _ := unstructured.NestedString(entry, "tag")
		items, _, _ := unstructured.NestedSlice(entry, "items")
		if tag == "" || len(items) == 0 {
			continue
		}
		current, _ := items[0].(map[string]any)
		if digest, _, _ := unstructured.NestedString(current, "image"); digest == image.DigestStr() {
			tags = append(tags, tag)
		}
	}
	for _, tag := range tags {
		streamTag := &unstructured.Unstructured{}
		streamTag.SetGroupVersionKind(imageStreamTagGVK)
		streamTag.SetNamespace(namespace)
		streamTag.SetName(streamName + ":" + tag)
		if err := r.Delete(ctx, streamTag); client.IgnoreNotFound(err) != nil {
			return true, imageStreamError(fmt.Errorf("delete ImageStreamTag %s/%s: %w", namespace, streamTag.GetName(), err))
		}
	}
	return true, nil
}

// servesImageStreams reports whether an endpoint is the service of the registry of OpenShift.
func servesImageStreams(endpoint string) bool {
	host, _, _ := strings.Cut(endpoint, ":")
	return strings.TrimSuffix(host, ".cluster.local") == "image-registry.openshift-image-registry.svc"
}

// imageStreamError marks an error of the image API that trying again does not fix.
func imageStreamError(err error) error {
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) || apierrors.IsInvalid(err) || apierrors.IsBadRequest(err) {
		return registry.PermanentDeleteError(err)
	}
	return err
}

// otherImageUser returns what else uses the image of a KernelCache that is being deleted, or "": a
// KernelCache that is not being deleted, or a capture that pushed the same image and gets its
// KernelCache once it is complete and signed.
func (r *KernelCacheReconciler) otherImageUser(ctx context.Context, kernelCache *v1alpha1.KernelCache) (string, error) {
	image := kernelCache.Spec.Artifact.ImageReference
	caches := &v1alpha1.KernelCacheList{}
	if err := r.List(ctx, caches); err != nil {
		return "", err
	}
	for i := range caches.Items {
		other := &caches.Items[i]
		if other.DeletionTimestamp.IsZero() && sameImage(other.Spec.Artifact.ImageReference, image) {
			return "KernelCache " + other.Namespace + "/" + other.Name, nil
		}
	}
	captures := &v1alpha1.KernelCacheCaptureList{}
	if err := r.List(ctx, captures); err != nil {
		return "", err
	}
	for i := range captures.Items {
		capture := &captures.Items[i]
		if capture.Status.KernelCacheRef == nil && capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed &&
			sameImage(capture.Status.RuntimeResult[runtimeResultImageReferenceKey], image) {
			return "KernelCacheCapture " + capture.Namespace + "/" + capture.Name, nil
		}
	}
	return "", nil
}

// sameImage reports whether two image references name the same repository and digest.
func sameImage(a, b string) bool {
	digestA, errA := name.NewDigest(a)
	digestB, errB := name.NewDigest(b)
	if errA != nil || errB != nil {
		return a == b
	}
	return digestA.Context().Name() == digestB.Context().Name() && digestA.DigestStr() == digestB.DigestStr()
}

// releaseKernelCache removes the image finalizer, so that the KernelCache goes.
func (r *KernelCacheReconciler) releaseKernelCache(ctx context.Context, kernelCache *v1alpha1.KernelCache) error {
	base := kernelCache.DeepCopy()
	controllerutil.RemoveFinalizer(kernelCache, constants.KernelCacheImageFinalizer)
	return client.IgnoreNotFound(r.Patch(ctx, kernelCache, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

// maxEventNote is the longest note that the API server takes in an event.
const maxEventNote = 1024

func (r *KernelCacheReconciler) recordEvent(kernelCache *v1alpha1.KernelCache, eventType, reason, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	note = fmt.Sprintf(note, args...)
	if len(note) > maxEventNote {
		note = strings.ToValidUTF8(note[:maxEventNote-3], "") + "..."
	}
	r.Recorder.Eventf(kernelCache, nil, eventType, reason, actionDeleteImage, "%s", note)
}
