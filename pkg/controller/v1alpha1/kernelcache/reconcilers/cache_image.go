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

	"github.com/go-logr/logr"
	"github.com/google/go-containerregistry/pkg/name"
	ociremote "github.com/sigstore/cosign/v3/pkg/oci/remote"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	"github.com/talt5/localmodelcache/pkg/utils"
)

var (
	imageStreamGVK    = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStream"}
	imageStreamTagGVK = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStreamTag"}
)

const (
	// imageDeletionDeadline is how long after its deletion a KernelCache or a capture waits for a
	// registry that cannot be reached, or that fails, to delete its image.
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
// deleted, then lets the KernelCache go.
func (r *KernelCacheReconciler) finalizeKernelCache(ctx context.Context, kernelCache *v1alpha1.KernelCache) (ctrl.Result, error) {
	if !controllerutil.ContainsFinalizer(kernelCache, constants.KernelCacheImageFinalizer) {
		return ctrl.Result{}, nil
	}
	return r.images().finalize(ctx, kernelCache, "KernelCache", kernelCache.Spec.Artifact.ImageReference)
}

func (r *KernelCacheReconciler) images() *imageDeleter {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	return &imageDeleter{Client: r.Client, reader: reader, recorder: r.Recorder, log: r.Log}
}

// imageDeleter deletes the images that the controller pushed from the registry, with the object that
// stands for them: a KernelCache, or a capture that never got one.
type imageDeleter struct {
	client.Client
	reader   client.Reader
	recorder events.EventRecorder
	log      logr.Logger
}

// finalize deletes the image and signature of an object that is being deleted, then lets the object
// go. It keeps an image that something else uses. It retries a registry that cannot be reached, or
// that fails, until imageDeletionDeadline after the deletion, and gives up at once on a refusal; then
// a Warning event names the image to delete by hand.
func (r *imageDeleter) finalize(ctx context.Context, owner client.Object, kind, image string) (ctrl.Result, error) {
	err := r.deleteImage(ctx, owner, image)
	if err == nil {
		return ctrl.Result{}, r.release(ctx, owner)
	}
	if left := imageDeletionDeadline - time.Since(owner.GetDeletionTimestamp().Time); left > 0 && !registry.IsPermanentDeleteError(err) {
		r.log.Info("Cannot delete the image of a deleted "+kind+" yet", "object", client.ObjectKeyFromObject(owner),
			"image", image, "error", err.Error())
		return ctrl.Result{RequeueAfter: min(imageDeletionRetryDelay, left)}, nil
	}
	// A namespace that is being deleted takes no new events.
	r.log.Error(err, "Did not delete the image of a deleted "+kind+" and its signature from the registry; delete them by hand",
		"object", client.ObjectKeyFromObject(owner), "image", image)
	r.recordEvent(owner, corev1.EventTypeWarning, reasonImageDeletionFailed,
		"Did not delete image %s and its signature from the registry; delete them by hand: %v", image, err)
	return ctrl.Result{}, r.release(ctx, owner)
}

// deleteImage deletes the image of an object that is being deleted, unless the policy retains it or
// something else uses it, and records which.
func (r *imageDeleter) deleteImage(ctx context.Context, owner client.Object, image string) error {
	config, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		return err
	}
	if config.Registry.ImagePolicy != kernelcacheconfig.KernelCacheRegistryImagePolicyDelete {
		return nil
	}
	user, err := r.otherImageUser(ctx, image)
	if err != nil {
		return err
	}
	if user != "" {
		r.recordEvent(owner, corev1.EventTypeNormal, reasonImageRetained,
			"Kept image %s in the registry, since %s uses it too", image, user)
		return nil
	}
	inImageStream, err := r.deleteImageStreamTags(ctx, r.reader, image, config.Registry)
	if err != nil {
		return err
	}
	if !inImageStream {
		if err := registry.DeleteControllerImage(ctx, r.reader, owner.GetNamespace(), config.Registry, image); err != nil {
			return err
		}
	}
	r.recordEvent(owner, corev1.EventTypeNormal, reasonImageDeleted, "Deleted image %s and its signature from the registry", image)
	return nil
}

// deleteImageStreamTags deletes, from an OpenShift image stream, the tags of an image and of its
// signature, since the registry of OpenShift deletes no image by digest. The image pruner of
// the cluster then frees them. It reports false when the image is not in an image stream of this
// cluster that the configured registry serves.
func (r *imageDeleter) deleteImageStreamTags(ctx context.Context, reader client.Reader, imageRef string, config kernelcacheconfig.KernelCacheRegistryConfig) (bool, error) {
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

// otherImageUser returns what else uses the image of an object that is being deleted, or "": a
// KernelCache or a capture that is not being deleted. The capture pushed the same image and gets its
// KernelCache once it is complete and signed, or deletes the image when it goes without one.
func (r *imageDeleter) otherImageUser(ctx context.Context, image string) (string, error) {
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
		if capture.DeletionTimestamp.IsZero() && capture.Status.KernelCacheRef == nil && capture.Status.Phase != v1alpha1.KernelCacheCapturePhaseFailed &&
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

// release removes the image finalizer, so that the object goes.
func (r *imageDeleter) release(ctx context.Context, owner client.Object) error {
	base := owner.DeepCopyObject().(client.Object)
	controllerutil.RemoveFinalizer(owner, constants.KernelCacheImageFinalizer)
	return client.IgnoreNotFound(r.Patch(ctx, owner, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})))
}

func (r *imageDeleter) recordEvent(owner client.Object, eventType, reason, note string, args ...any) {
	if r.recorder == nil {
		return
	}
	r.recorder.Eventf(owner, nil, eventType, reason, actionDeleteImage, "%s", utils.EventNote(fmt.Sprintf(note, args...)))
}
