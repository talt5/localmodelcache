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
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr/funcr"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	securityfixture "github.com/talt5/localmodelcache/pkg/kernelcache/security/fixture"
	"github.com/talt5/localmodelcache/pkg/utils"
)

// imageRegistry is an in-memory registry that answers every manifest DELETE with refuse when
// it is set.
type imageRegistry struct {
	refuse int
	next   http.Handler
}

func (r *imageRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method == http.MethodDelete && r.refuse != 0 {
		w.WriteHeader(r.refuse)
		return
	}
	r.next.ServeHTTP(w, req)
}

type imageHarness struct {
	t          *testing.T
	host       string
	reconciler *KernelCacheReconciler
	client     client.Client
	recorder   *events.FakeRecorder
}

// newImageHarness starts a registry that refuses deletes with refuse, unless it is 0, and a
// fake client with the config and the given objects.
func newImageHarness(t *testing.T, refuse int, registryConfig string, objects ...client.Object) *imageHarness {
	t.Helper()
	server := httptest.NewServer(&imageRegistry{refuse: refuse, next: ggcrregistry.New()})
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	if registryConfig == "" {
		registryConfig = `{"endpoint":"` + u.Host + `"}`
	}

	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data: map[string]string{
			"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":` + registryConfig + `}`,
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{configMap}, objects...)...).
		WithStatusSubresource(&v1alpha1.KernelCache{}).Build()
	recorder := events.NewFakeRecorder(8)
	return &imageHarness{
		t:          t,
		host:       u.Host,
		reconciler: &KernelCacheReconciler{Client: k8sClient, Recorder: recorder},
		client:     k8sClient,
		recorder:   recorder,
	}
}

// pushSignedImage pushes a signed image to the harness registry and returns its digest reference.
func (h *imageHarness) pushSignedImage(repo string) name.Digest {
	h.t.Helper()
	ref, digest := securityfixture.PushImage(h.t, h.host, repo)
	ca := securityfixture.NewCA(h.t)
	key, leaf := ca.IssueLeaf(h.t)
	securityfixture.Sign(h.t, ref, digest, key, leaf, ca.CertPEM)
	return ref.Context().Digest(digest)
}

func (h *imageHarness) imageExists(image name.Digest) bool {
	h.t.Helper()
	_, err := remote.Head(image)
	return err == nil
}

func (h *imageHarness) reconcile(cache *v1alpha1.KernelCache) reconcile.Result {
	h.t.Helper()
	result, err := h.reconciler.Reconcile(h.t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(h.t, err)
	return result
}

// deleteAndReconcile deletes a cache and reconciles it once.
func (h *imageHarness) deleteAndReconcile(cache *v1alpha1.KernelCache) reconcile.Result {
	h.t.Helper()
	require.NoError(h.t, h.client.Delete(h.t.Context(), cache))
	return h.reconcile(cache)
}

func (h *imageHarness) gone(cache *v1alpha1.KernelCache) bool {
	h.t.Helper()
	err := h.client.Get(h.t.Context(), client.ObjectKeyFromObject(cache), &v1alpha1.KernelCache{})
	if apierrors.IsNotFound(err) {
		return true
	}
	require.NoError(h.t, err)
	return false
}

func (h *imageHarness) finalizers(cache *v1alpha1.KernelCache) []string {
	h.t.Helper()
	current := &v1alpha1.KernelCache{}
	require.NoError(h.t, h.client.Get(h.t.Context(), client.ObjectKeyFromObject(cache), current))
	return current.Finalizers
}

// capturedCache is a KernelCache as the controller creates it from a capture.
func capturedCache(name, imageRef string, finalizers ...string) *v1alpha1.KernelCache {
	return &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   "team",
			UID:         types.UID(name + "-uid"),
			Annotations: map[string]string{constants.KernelCacheNodeGroupSelectionSourceAnnotationKey: "annotation"},
			Finalizers:  finalizers,
		},
		Spec: v1alpha1.KernelCacheSpec{
			Artifact: v1alpha1.KernelCacheArtifact{
				ImageReference: imageRef,
				CachePaths:     []v1alpha1.KernelCachePath{{OCIPath: "io.vllm.cache"}},
			},
			NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
		},
	}
}

func someImage(host string) string {
	return host + "/team/kernel-cache-vllm@sha256:" + strings.Repeat("a", 64)
}

func TestReconcileAddsImageFinalizerToCapturedCaches(t *testing.T) {
	captured := capturedCache("captured", someImage("registry.example"))
	handMade := capturedCache("hand-made", someImage("registry.example"))
	handMade.Annotations = nil
	h := newImageHarness(t, 0, "", captured, handMade)

	h.reconcile(captured)
	h.reconcile(handMade)

	require.Equal(t, []string{constants.KernelCacheImageFinalizer}, h.finalizers(captured))
	require.Empty(t, h.finalizers(handMade), "the controller never deletes the image of a KernelCache made by hand")
}

func TestReconcileRemovesImageFinalizerWhenThePolicyRetainsImages(t *testing.T) {
	captured := capturedCache("captured", someImage("registry.example"), constants.KernelCacheImageFinalizer, "example.com/other")
	h := newImageHarness(t, 0, `{"endpoint":"registry.example","imagePolicy":"retain"}`, captured)

	h.reconcile(captured)

	require.Equal(t, []string{"example.com/other"}, h.finalizers(captured), "other finalizers stay")
}

func TestDeletingACapturedCacheDeletesItsImage(t *testing.T) {
	h := newImageHarness(t, 0, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	other := h.pushSignedImage("team/kernel-cache-other")
	cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
	require.NoError(t, h.client.Create(t.Context(), cache))

	result := h.deleteAndReconcile(cache)

	require.Zero(t, result.RequeueAfter)
	require.True(t, h.gone(cache))
	require.False(t, h.imageExists(image))
	require.True(t, h.imageExists(other))
	event := requireRecordedEvent(t, h.recorder.Events)
	require.True(t, strings.HasPrefix(event, "Normal ImageDeleted "), event)
	require.Contains(t, event, image.String())
}

func TestDeletingACacheKeepsAnImageThatAnotherCacheUses(t *testing.T) {
	h := newImageHarness(t, 0, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
	copied := capturedCache("copied", image.String())
	copied.Namespace = "other-team"
	copied.Annotations = nil
	require.NoError(t, h.client.Create(t.Context(), cache))
	require.NoError(t, h.client.Create(t.Context(), copied))

	h.deleteAndReconcile(cache)

	require.True(t, h.gone(cache))
	require.True(t, h.imageExists(image))
	event := requireRecordedEvent(t, h.recorder.Events)
	require.True(t, strings.HasPrefix(event, "Normal ImageRetained "), event)
	require.Contains(t, event, "other-team/copied")
}

// A capture can push the image of a KernelCache that is being deleted: a runtime that compiles the
// same files again gives the same image.
func TestDeletingACacheKeepsAnImageThatACaptureWaitsFor(t *testing.T) {
	for name, tc := range map[string]struct {
		status v1alpha1.KernelCacheCaptureStatus
		keeps  bool
	}{
		"pushed, not complete yet":            {status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhasePushing}, keeps: true},
		"complete, without a KernelCache yet": {status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseComplete}, keeps: true},
		"complete, with the KernelCache that is being deleted": {status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete, KernelCacheRef: &v1alpha1.NamespacedName{Namespace: "team", Name: "captured"},
		}},
		"failed after the push": {status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseFailed}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newImageHarness(t, 0, "")
			image := h.pushSignedImage("team/kernel-cache-vllm")
			captured := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
			require.NoError(t, h.client.Create(t.Context(), captured))
			capture := &v1alpha1.KernelCacheCapture{ObjectMeta: metav1.ObjectMeta{Name: "vllm-kcc", Namespace: "team"}, Status: tc.status}
			capture.Status.RuntimeResult = map[string]string{runtimeResultImageReferenceKey: image.String()}
			require.NoError(t, h.client.Create(t.Context(), capture))

			h.deleteAndReconcile(captured)

			require.True(t, h.gone(captured))
			require.Equal(t, tc.keeps, h.imageExists(image))
			event := <-h.recorder.Events
			if tc.keeps {
				require.Contains(t, event, "ImageRetained")
				require.Contains(t, event, "KernelCacheCapture team/vllm-kcc")
			}
		})
	}
}

func TestDeletingACapturedCacheWithThePolicyRetainKeepsItsImage(t *testing.T) {
	h := newImageHarness(t, 0, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
	require.NoError(t, h.client.Create(t.Context(), cache))
	configMap := &corev1.ConfigMap{}
	require.NoError(t, h.client.Get(t.Context(), client.ObjectKey{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, configMap))
	configMap.Data["kernelcache"] = `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"` + h.host + `","imagePolicy":"retain"}}`
	require.NoError(t, h.client.Update(t.Context(), configMap))

	h.deleteAndReconcile(cache)

	require.True(t, h.gone(cache))
	require.True(t, h.imageExists(image))
}

func TestDeletingACapturedCacheGivesUpOnARefusal(t *testing.T) {
	h := newImageHarness(t, http.StatusMethodNotAllowed, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
	require.NoError(t, h.client.Create(t.Context(), cache))

	result := h.deleteAndReconcile(cache)

	require.Zero(t, result.RequeueAfter)
	require.True(t, h.gone(cache), "a registry that refuses does not hold the KernelCache")
	require.True(t, h.imageExists(image))
	event := requireRecordedEvent(t, h.recorder.Events)
	require.True(t, strings.HasPrefix(event, "Warning ImageDeletionFailed "), event)
	require.Contains(t, event, image.String())
}

func TestDeletingACapturedCacheRefusesAnImageOfAnotherRegistry(t *testing.T) {
	other := newImageHarness(t, 0, "")
	image := other.pushSignedImage("team/kernel-cache-vllm")
	cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
	h := newImageHarness(t, 0, `{"endpoint":"registry.example"}`, cache)

	h.deleteAndReconcile(cache)

	require.True(t, h.gone(cache))
	require.True(t, other.imageExists(image), "the controller deletes only images in its configured registry")
	event := requireRecordedEvent(t, h.recorder.Events)
	require.True(t, strings.HasPrefix(event, "Warning ImageDeletionFailed "), event)
}

func TestDeletingACapturedCacheRetriesAnUnreachableRegistry(t *testing.T) {
	server := httptest.NewServer(ggcrregistry.New())
	host := strings.TrimPrefix(server.URL, "http://")
	server.Close()
	image := someImage(host)

	t.Run("within ten minutes", func(t *testing.T) {
		cache := capturedCache("captured", image, constants.KernelCacheImageFinalizer)
		h := newImageHarness(t, 0, `{"endpoint":"`+host+`"}`, cache)

		result := h.deleteAndReconcile(cache)

		require.Positive(t, result.RequeueAfter)
		require.LessOrEqual(t, result.RequeueAfter, imageDeletionRetryDelay)
		require.False(t, h.gone(cache), "the KernelCache waits while the registry may come back")
		require.Empty(t, h.recorder.Events)
	})
	t.Run("after ten minutes", func(t *testing.T) {
		cache := capturedCache("captured", image, constants.KernelCacheImageFinalizer)
		cache.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-imageDeletionDeadline - time.Second)}
		h := newImageHarness(t, 0, `{"endpoint":"`+host+`"}`, cache)

		result := h.reconcile(cache)

		require.Zero(t, result.RequeueAfter)
		require.True(t, h.gone(cache))
		event := requireRecordedEvent(t, h.recorder.Events)
		require.True(t, strings.HasPrefix(event, "Warning ImageDeletionFailed "), event)
	})
	t.Run("near the deadline", func(t *testing.T) {
		cache := capturedCache("captured", image, constants.KernelCacheImageFinalizer)
		cache.DeletionTimestamp = &metav1.Time{Time: time.Now().Add(-imageDeletionDeadline + 5*time.Second)}
		h := newImageHarness(t, 0, `{"endpoint":"`+host+`"}`, cache)

		result := h.reconcile(cache)

		require.Positive(t, result.RequeueAfter)
		require.LessOrEqual(t, result.RequeueAfter, 5*time.Second, "the last try is at the deadline")
	})
}

// When a namespace is deleted, its ConfigMap with the CA of the registry goes before its caches do.
func TestDeletingANamespaceDeletesTheImagesOfItsCaches(t *testing.T) {
	server := httptest.NewTLSServer(ggcrregistry.New())
	t.Cleanup(server.Close)
	host := strings.TrimPrefix(server.URL, "https://")
	registryConfig := `{"endpoint":"` + host + `","caConfigMapRef":{"name":"registry-ca","key":"ca.crt"}}`
	registryCA := func(namespace string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "registry-ca", Namespace: namespace},
			Data:       map[string]string{"ca.crt": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))},
		}
	}
	push := func(t *testing.T) name.Digest {
		t.Helper()
		content, err := random.Image(256, 1)
		require.NoError(t, err)
		digest, err := content.Digest()
		require.NoError(t, err)
		image, err := name.NewDigest(host + "/team/kernel-cache-vllm@" + digest.String())
		require.NoError(t, err)
		require.NoError(t, remote.Write(image, content, remote.WithTransport(server.Client().Transport)))
		return image
	}

	t.Run("with the CA in the controller's namespace", func(t *testing.T) {
		image := push(t)
		cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
		h := newImageHarness(t, 0, registryConfig, cache, registryCA(constants.SystemNamespace))

		h.deleteAndReconcile(cache)

		require.True(t, h.gone(cache))
		_, err := remote.Head(image, remote.WithTransport(server.Client().Transport))
		require.Error(t, err, "the image is gone")
	})
	t.Run("with the CA nowhere", func(t *testing.T) {
		image := push(t)
		cache := capturedCache("captured", image.String(), constants.KernelCacheImageFinalizer)
		h := newImageHarness(t, 0, registryConfig, cache)
		log := &strings.Builder{}
		h.reconciler.Log = funcr.New(func(_, args string) { log.WriteString(args + "\n") }, funcr.Options{})

		result := h.deleteAndReconcile(cache)

		require.Zero(t, result.RequeueAfter)
		require.True(t, h.gone(cache), "no retry brings the CA back, and the cache would hold the namespace")
		event := requireRecordedEvent(t, h.recorder.Events)
		require.True(t, strings.HasPrefix(event, "Warning ImageDeletionFailed "), event)
		require.Contains(t, log.String(), image.String(), "a namespace that is being deleted takes no event")
	})
}

const openShiftRegistry = "image-registry.openshift-image-registry.svc:5000"

var (
	imageStreamGVKForTest    = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStream"}
	imageStreamTagGVKForTest = schema.GroupVersionKind{Group: "image.openshift.io", Version: "v1", Kind: "ImageStreamTag"}
)

// newOpenShiftHarness is a fake client that serves the image API of OpenShift, with an image
// stream team/kernel-cache-vllm whose tags point at the given digests.
func newOpenShiftHarness(t *testing.T, tags map[string]string, funcs interceptor.Funcs, objects ...client.Object) (*KernelCacheReconciler, client.Client, *events.FakeRecorder) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	for _, gvk := range []schema.GroupVersionKind{imageStreamGVKForTest, imageStreamTagGVKForTest} {
		scheme.AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	statusTags := make([]any, 0, len(tags))
	for tag, digest := range tags {
		statusTags = append(statusTags, map[string]any{"tag": tag, "items": []any{map[string]any{"image": digest}}})
		streamTag := &unstructured.Unstructured{}
		streamTag.SetGroupVersionKind(imageStreamTagGVKForTest)
		streamTag.SetNamespace("team")
		streamTag.SetName("kernel-cache-vllm:" + tag)
		objects = append(objects, streamTag)
	}
	stream := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{
		"dockerImageRepository": openShiftRegistry + "/team/kernel-cache-vllm",
		"tags":                  statusTags,
	}}}
	stream.SetGroupVersionKind(imageStreamGVKForTest)
	stream.SetNamespace("team")
	stream.SetName("kernel-cache-vllm")
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data: map[string]string{
			"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"` + openShiftRegistry + `"}}`,
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(append([]client.Object{configMap, stream}, objects...)...).
		WithInterceptorFuncs(funcs).Build()
	recorder := events.NewFakeRecorder(8)
	return &KernelCacheReconciler{Client: k8sClient, Recorder: recorder}, k8sClient, recorder
}

func imageStreamTags(t *testing.T, k8sClient client.Client) []string {
	t.Helper()
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(imageStreamTagGVKForTest.GroupVersion().WithKind("ImageStreamTagList"))
	require.NoError(t, k8sClient.List(t.Context(), list, client.InNamespace("team")))
	names := make([]string, 0, len(list.Items))
	for _, item := range list.Items {
		names = append(names, item.GetName())
	}
	return names
}

func TestDeletingACapturedCacheDeletesItsTagsFromAnOpenShiftImageStream(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	signature := "sha256-" + strings.Repeat("a", 64) + ".sig"
	cache := capturedCache("captured", openShiftRegistry+"/team/kernel-cache-vllm@"+digest, constants.KernelCacheImageFinalizer)
	reconciler, k8sClient, recorder := newOpenShiftHarness(t, map[string]string{
		"capture-1": digest,
		"capture-2": "sha256:" + strings.Repeat("c", 64),
		signature:   "sha256:" + strings.Repeat("b", 64),
	}, interceptor.Funcs{}, cache)
	require.NoError(t, k8sClient.Delete(t.Context(), cache))

	_, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"kernel-cache-vllm:capture-2"}, imageStreamTags(t, k8sClient),
		"the tags of the image and its signature go, and the image pruner frees them; other tags stay")
	require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), &v1alpha1.KernelCache{})))
	event := requireRecordedEvent(t, recorder.Events)
	require.True(t, strings.HasPrefix(event, "Normal ImageDeleted "), event)
}

func TestDeletingACapturedCacheGivesUpWhenItMayNotDeleteImageStreamTags(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	cache := capturedCache("captured", openShiftRegistry+"/team/kernel-cache-vllm@"+digest, constants.KernelCacheImageFinalizer)
	forbidden := interceptor.Funcs{Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
		if obj.GetObjectKind().GroupVersionKind().Kind == "ImageStreamTag" {
			return apierrors.NewForbidden(schema.GroupResource{Group: "image.openshift.io", Resource: "imagestreamtags"}, obj.GetName(), errors.New("denied"))
		}
		return c.Delete(ctx, obj, opts...)
	}}
	reconciler, k8sClient, recorder := newOpenShiftHarness(t, map[string]string{"capture-1": digest}, forbidden, cache)
	require.NoError(t, k8sClient.Delete(t.Context(), cache))

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)

	require.Zero(t, result.RequeueAfter)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), &v1alpha1.KernelCache{})))
	event := requireRecordedEvent(t, recorder.Events)
	require.True(t, strings.HasPrefix(event, "Warning ImageDeletionFailed "), event)
}

// Deleting a namespace on OpenShift also deletes its image streams, and the image pruner frees
// their images. The registry itself refuses to delete them.
func TestDeletingACapturedCacheWhoseImageStreamIsGone(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	cache := capturedCache("captured", openShiftRegistry+"/gone/kernel-cache-vllm@"+digest, constants.KernelCacheImageFinalizer)
	reconciler, k8sClient, recorder := newOpenShiftHarness(t, nil, interceptor.Funcs{}, cache)
	require.NoError(t, k8sClient.Delete(t.Context(), cache))

	result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)

	require.Zero(t, result.RequeueAfter)
	require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), &v1alpha1.KernelCache{})))
	event := requireRecordedEvent(t, recorder.Events)
	require.True(t, strings.HasPrefix(event, "Normal ImageDeleted "), event)
}

func TestDeletingTwoCachesWithTheSameImageDeletesIt(t *testing.T) {
	h := newImageHarness(t, 0, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	first := capturedCache("first", image.String(), constants.KernelCacheImageFinalizer)
	second := capturedCache("second", image.String(), constants.KernelCacheImageFinalizer)
	require.NoError(t, h.client.Create(t.Context(), first))
	require.NoError(t, h.client.Create(t.Context(), second))
	require.NoError(t, h.client.Delete(t.Context(), second))

	h.deleteAndReconcile(first)

	require.True(t, h.gone(first))
	require.False(t, h.imageExists(image), "a KernelCache that is being deleted does not keep the image")
}

func TestSameImage(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	tests := []struct {
		a, b string
		same bool
	}{
		{a: "registry.example/team/cache" + digest, b: "registry.example/team/cache" + digest, same: true},
		{a: "docker.io/library/cache" + digest, b: "cache" + digest, same: true},
		{a: "registry.example/team/cache" + digest, b: "registry.example/other/cache" + digest, same: false},
		{a: "registry.example/team/cache" + digest, b: "other.example/team/cache" + digest, same: false},
		{a: "registry.example/team/cache" + digest, b: "registry.example/team/cache@sha256:" + strings.Repeat("b", 64), same: false},
	}
	for _, test := range tests {
		require.Equal(t, test.same, sameImage(test.a, test.b), "%s and %s", test.a, test.b)
	}
}

func TestDeletingACapturedCacheIgnoresAnImageStreamOfAnotherRegistry(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	// The image is in a registry of this name, but the image stream of the same path is served
	// by the registry of OpenShift under another name.
	cache := capturedCache("captured", "registry.example/team/kernel-cache-vllm@"+digest, constants.KernelCacheImageFinalizer)
	reconciler, k8sClient, _ := newOpenShiftHarness(t, map[string]string{"capture-1": digest}, interceptor.Funcs{}, cache)
	configMap := &corev1.ConfigMap{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, configMap))
	configMap.Data["kernelcache"] = `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"registry.example"}}`
	require.NoError(t, k8sClient.Update(t.Context(), configMap))
	require.NoError(t, k8sClient.Delete(t.Context(), cache))

	_, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"kernel-cache-vllm:capture-1"}, imageStreamTags(t, k8sClient))
}

func TestImageEventNotesFitAnEvent(t *testing.T) {
	recorder := events.NewFakeRecorder(1)
	reconciler := &KernelCacheReconciler{Recorder: recorder}

	reconciler.images().recordEvent(capturedCache("captured", someImage("registry.example")), corev1.EventTypeWarning, reasonImageDeletionFailed,
		"Did not delete image: %v", errors.New(strings.Repeat("é", 2000)))

	event := requireRecordedEvent(t, recorder.Events)
	note := strings.TrimPrefix(event, "Warning ImageDeletionFailed ")
	require.LessOrEqual(t, len(note), utils.MaxEventNote, "the API server refuses a longer note")
	require.True(t, strings.HasSuffix(note, "..."))
	require.True(t, utf8.ValidString(note))
}
