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
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

// completeCapture is a capture that pushed an image and has no KernelCache, such as one whose Pod names
// a node group that does not exist.
func completeCapture(name, image string, finalizers ...string) *v1alpha1.KernelCacheCapture {
	capture := completedUnsignedCapture(name, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}})
	capture.UID = types.UID(name + "-uid")
	capture.Labels = map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}
	capture.Finalizers = finalizers
	capture.Status.RuntimeResult[runtimeResultImageReferenceKey], capture.Status.Artifact.ImageReference = image, image
	capture.Status.Signing = &v1alpha1.KernelCacheSigningStatus{Mode: "none", State: v1alpha1.KernelCacheArtifactSecurityStateSkipped}
	return capture
}

func (h *imageHarness) reconcileCaptures() ctrl.Result {
	h.t.Helper()
	reconciler := &KernelCacheCaptureReconciler{Client: h.client, Reader: h.client, Recorder: h.recorder}
	result, err := reconciler.Reconcile(h.t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(h.t, err)
	return result
}

func (h *imageHarness) captures() map[string][]string {
	h.t.Helper()
	list := &v1alpha1.KernelCacheCaptureList{}
	require.NoError(h.t, h.client.List(h.t.Context(), list))
	finalizers := map[string][]string{}
	for _, capture := range list.Items {
		finalizers[capture.Name] = capture.Finalizers
	}
	return finalizers
}

func (h *imageHarness) configure(config string) {
	h.t.Helper()
	configMap := &corev1.ConfigMap{}
	require.NoError(h.t, h.client.Get(h.t.Context(), client.ObjectKey{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, configMap))
	configMap.Data["kernelcache"] = config
	require.NoError(h.t, h.client.Update(h.t.Context(), configMap))
}

func TestOnlyACaptureThatHoldsItsImageHasTheImageFinalizer(t *testing.T) {
	image := someImage("registry.example")
	held := []string{constants.KernelCacheImageFinalizer}
	for name, test := range map[string]struct {
		change func(*v1alpha1.KernelCacheCapture)
		policy string
		// off turns the kernel cache off, and orphaned leaves out the Deployment.
		off, orphaned bool
		want          []string
	}{
		"complete without a KernelCache": {want: held},
		"with a KernelCache": {change: func(capture *v1alpha1.KernelCacheCapture) {
			capture.Status.KernelCacheRef = &v1alpha1.NamespacedName{Namespace: "team", Name: "cache"}
		}},
		"made by hand":              {change: func(capture *v1alpha1.KernelCacheCapture) { capture.Labels = nil }},
		"the policy retains images": {policy: "retain"},
		// Nothing else happens to these captures, and they would keep the finalizer for good.
		"the kernel cache is turned off":                                 {off: true, want: held},
		"the kernel cache is turned off and the policy retains images":   {off: true, policy: "retain"},
		"its Deployment was deleted alone":                               {orphaned: true, want: held},
		"its Deployment was deleted alone and the policy retains images": {orphaned: true, policy: "retain"},
	} {
		for _, before := range [][]string{nil, held} {
			t.Run(name+" "+strings.Join(before, ""), func(t *testing.T) {
				capture := completeCapture("capture", image, before...)
				if test.change != nil {
					test.change(capture)
				}
				objects := []client.Object{capture}
				if !test.orphaned {
					objects = append(objects, &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}})
				}
				h := newImageHarness(t, 0, "", objects...)
				h.configure(fmt.Sprintf(`{"enabled":%t,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"registry.example","imagePolicy":%q}}`, !test.off, test.policy))
				h.reconcileCaptures()
				require.Equal(t, test.want, h.captures()["capture"])
			})
		}
	}
}

// While the kernel cache is turned off, the controller does nothing else to a capture, such as signing it.
func TestCapturesWaitWhileTheKernelCacheIsTurnedOff(t *testing.T) {
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"}}
	capture := completedUnsignedCapture("capture", deployment)
	config := certModeConfig("registry.example")
	k8sClient := artifactSecurityClient(t, deployment, capture, config)
	for _, enabled := range []bool{false, true} {
		config.Data["kernelcache"] = fmt.Sprintf(`{"enabled":%t,"artifactSecurity":{"mode":"none"}}`, enabled)
		require.NoError(t, k8sClient.Update(t.Context(), config))
		_, err := (&KernelCacheCaptureReconciler{Client: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
		require.NoError(t, err)
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
		require.Equal(t, enabled, capture.Status.Signing != nil)
	}
}

// Its Deployment or namespace is deleted, and the capture with it. Nothing else knows the image.
func TestDeletingACaptureWithoutAKernelCacheDeletesItsImage(t *testing.T) {
	for name, test := range map[string]struct {
		config string
		// others also have the image.
		others func(image string) []client.Object
		// keeps is what the event names when the image stays, and silent when no event is recorded.
		keeps  string
		silent bool
	}{
		"nothing else uses it": {},
		"the kernel cache is turned off": {
			config: `{"enabled":false,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"HOST"}}`,
		},
		"the policy retains images": {
			config: `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"HOST","imagePolicy":"retain"}}`, silent: true,
		},
		"a KernelCache has it": {others: func(image string) []client.Object {
			return []client.Object{capturedCache("copied", image)}
		}, keeps: "KernelCache team/copied"},
		"its own KernelCache was just made": {others: func(image string) []client.Object {
			return []client.Object{capturedCache(capturedKernelCacheName(completeCapture("capture", image)), image)}
		}, silent: true},
		"another capture holds it": {others: func(image string) []client.Object {
			return []client.Object{completeCapture("other", image, constants.KernelCacheImageFinalizer)}
		}, keeps: "KernelCacheCapture team/other"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newImageHarness(t, 0, "")
			image := h.pushSignedImage("team/kernel-cache-vllm")
			if test.config != "" {
				h.configure(strings.ReplaceAll(test.config, "HOST", h.host))
			}
			capture := completeCapture("capture", image.String(), constants.KernelCacheImageFinalizer)
			require.NoError(t, h.client.Create(t.Context(), capture))
			if test.others != nil {
				for _, other := range test.others(image.String()) {
					require.NoError(t, h.client.Create(t.Context(), other))
				}
			}

			require.NoError(t, h.client.Delete(t.Context(), capture))
			require.Zero(t, h.reconcileCaptures().RequeueAfter)

			require.NotContains(t, h.captures(), "capture")
			require.Equal(t, test.keeps != "" || test.silent, h.imageExists(image))
			switch {
			case test.silent:
				require.Empty(t, h.recorder.Events)
			case test.keeps != "":
				event := requireRecordedEvent(t, h.recorder.Events)
				require.True(t, strings.HasPrefix(event, "Normal ImageRetained "), event)
				require.Contains(t, event, test.keeps)
			default:
				event := requireRecordedEvent(t, h.recorder.Events)
				require.True(t, strings.HasPrefix(event, "Normal ImageDeleted "), event)
			}
		})
	}
}

// Two captures of one image can go together, such as with their namespace.
func TestDeletingAllCapturesOfAnImageDeletesIt(t *testing.T) {
	h := newImageHarness(t, 0, "")
	image := h.pushSignedImage("team/kernel-cache-vllm")
	for _, name := range []string{"first", "second"} {
		capture := completeCapture(name, image.String(), constants.KernelCacheImageFinalizer)
		require.NoError(t, h.client.Create(t.Context(), capture))
		require.NoError(t, h.client.Delete(t.Context(), capture))
	}

	h.reconcileCaptures()

	require.Empty(t, h.captures())
	require.False(t, h.imageExists(image))
}

func TestDeletingACaptureWaitsForAnUnreachableRegistry(t *testing.T) {
	server := httptest.NewServer(ggcrregistry.New())
	host := strings.TrimPrefix(server.URL, "http://")
	server.Close()
	capture := completeCapture("capture", someImage(host), constants.KernelCacheImageFinalizer)
	h := newImageHarness(t, 0, `{"endpoint":"`+host+`"}`, capture)
	require.NoError(t, h.client.Delete(t.Context(), capture))

	require.Equal(t, imageDeletionRetryDelay, h.reconcileCaptures().RequeueAfter)
	require.Contains(t, h.captures(), "capture", "the capture waits while the registry may come back")
}

// A KernelCache made from a capture that is being deleted would lose its image at once.
func TestACaptureThatIsBeingDeletedGetsNoKernelCache(t *testing.T) {
	capture := completeCapture("capture", someImage("registry.example"), constants.KernelCacheImageFinalizer)
	key := client.ObjectKey{Namespace: "team", Name: capturedKernelCacheName(capture)}
	h := newImageHarness(t, 0, "", capture)

	found, err := h.reconciler.findCompletedCapture(t.Context(), key)
	require.NoError(t, err)
	require.NotNil(t, found)
	require.NoError(t, h.client.Delete(t.Context(), capture))
	found, err = h.reconciler.findCompletedCapture(t.Context(), key)
	require.NoError(t, err)
	require.Nil(t, found)
}
