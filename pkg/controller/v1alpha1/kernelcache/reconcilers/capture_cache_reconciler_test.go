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
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

func TestCaptureRejectsKernelCacheWithDifferentImage(t *testing.T) {
	capture := &v1alpha1.KernelCacheCapture{}
	capture.Status.Artifact = &v1alpha1.KernelCacheArtifact{ImageReference: "registry.example.com/cache@sha256:aaa"}
	cache := &v1alpha1.KernelCache{}
	cache.Spec.Artifact.ImageReference = "registry.example.com/cache@sha256:bbb"
	r := &KernelCacheReconciler{}
	if err := r.setCaptureKernelCacheRef(context.Background(), capture, cache); err == nil {
		t.Fatal("expected mismatched images to be rejected")
	}
	if capture.Status.KernelCacheRef != nil {
		t.Fatal("mismatched cache must not be linked")
	}
}

func TestCaptureSigningAllowsCache(t *testing.T) {
	tests := []struct {
		name    string
		status  *v1alpha1.KernelCacheSigningStatus
		allowed bool
	}{
		{name: "missing status"},
		{name: "none skipped", status: &v1alpha1.KernelCacheSigningStatus{Mode: "none", State: v1alpha1.KernelCacheArtifactSecurityStateSkipped}, allowed: true},
		{name: "cert succeeded", status: &v1alpha1.KernelCacheSigningStatus{Mode: "cert", State: v1alpha1.KernelCacheArtifactSecurityStateSucceeded, Signed: true}, allowed: true},
		{name: "cert failed", status: &v1alpha1.KernelCacheSigningStatus{Mode: "cert", State: v1alpha1.KernelCacheArtifactSecurityStateFailed}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := captureSigningAllowsCache(test.status); got != test.allowed {
				t.Fatalf("expected %t, got %t", test.allowed, got)
			}
		})
	}
}

func TestUnchangedCaptureKeepsExistingKernelCache(t *testing.T) {
	capture := &v1alpha1.KernelCacheCapture{
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete,
			RuntimeResult: map[string]string{
				runtimeResultStateKey: runtimeResultUnchangedState,
			},
			Artifact:       &v1alpha1.KernelCacheArtifact{ImageReference: "registry.example.com/cache@sha256:aaa"},
			KernelCacheRef: &v1alpha1.NamespacedName{Namespace: "team", Name: "cache"},
			Signing: &v1alpha1.KernelCacheSigningStatus{
				Mode:  "none",
				State: v1alpha1.KernelCacheArtifactSecurityStateSkipped,
			},
			Conditions: []metav1.Condition{{Type: kernelCacheCaptureReadyConditionType, Status: metav1.ConditionTrue}},
		},
	}

	if !isCaptureComplete(capture) {
		t.Fatal("unchanged capture with an existing cache must remain complete")
	}
	capture.Status.KernelCacheRef = nil
	if isCaptureComplete(capture) {
		t.Fatal("unchanged capture without an existing cache must not be complete")
	}
}

func TestCaptureCompletionRequiresCurrentGeneration(t *testing.T) {
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete,
			RuntimeResult: map[string]string{
				runtimeResultStateKey:          runtimeResultSucceededState,
				runtimeResultImageReferenceKey: "registry.example.com/cache@sha256:aaa",
			},
			Artifact: &v1alpha1.KernelCacheArtifact{ImageReference: "registry.example.com/cache@sha256:aaa"},
			Signing: &v1alpha1.KernelCacheSigningStatus{
				Mode:  "none",
				State: v1alpha1.KernelCacheArtifactSecurityStateSkipped,
			},
			Conditions: []metav1.Condition{{
				Type:               kernelCacheCaptureReadyConditionType,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
			}},
		},
	}

	require.False(t, isCaptureComplete(capture))
	capture.Status.Conditions[0].ObservedGeneration = capture.Generation
	require.True(t, isCaptureComplete(capture))
}

func TestKernelCacheReconcilerCreatesKernelCacheFromCompletedCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "qwen-kernelcache-capture",
			Namespace:  "team",
			UID:        types.UID("capture-uid"),
			Generation: 1,
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef: v1alpha1.KernelCacheSourceRef{
				Kind: workload.KindDeployment,
				Name: "qwen",
			},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete,
			RuntimeResult: map[string]string{
				runtimeResultStateKey: runtimeResultSucceededState,
			},
			Artifact: &v1alpha1.KernelCacheArtifact{
				ImageReference: "registry.example.com/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				CachePaths: []v1alpha1.KernelCachePath{{
					ContainerName: "localmodelcache-container",
					ContainerPath: "/tmp/vllm",
					OCIPath:       "io.vllm.cache",
				}},
				Identity: v1alpha1.KernelCacheIdentity{
					Footprints: v1alpha1.KernelCacheFootprints{
						WorkloadFootprint:      "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
						CompatibilityFootprint: "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
					},
				},
			},
			Signing: &v1alpha1.KernelCacheSigningStatus{
				Mode:  "none",
				State: v1alpha1.KernelCacheArtifactSecurityStateSkipped,
			},
		},
	}
	capture.Status.RuntimeResult[runtimeResultImageReferenceKey] = capture.Status.Artifact.ImageReference
	capture.Status.RuntimeResult[runtimeResultCaptureSessionIDKey] = "session"
	capture.Status.RuntimeResult[runtimeResultSourcePodNameKey] = "model-pod"
	capture.Status.Conditions = []metav1.Condition{{
		Type:               kernelCacheCaptureReadyConditionType,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: capture.Generation,
	}}
	capture.Status.ActiveSession = &v1alpha1.KernelCacheCaptureSession{
		ID: "session", PodName: "model-pod", RequestedNodeGroup: "annotation-group",
	}
	secondCapture := capture.DeepCopy()
	secondCapture.Name = "qwen-kernelcache-capture-second"
	secondCapture.UID = types.UID("capture-uid-second")
	secondCapture.Status.Artifact.ImageReference = "registry.example.com/cache@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	secondCapture.Status.RuntimeResult[runtimeResultImageReferenceKey] = secondCapture.Status.Artifact.ImageReference
	secondCapture.Status.KernelCacheRef = nil
	require.True(t, isCaptureComplete(capture), "capture fixture must be complete")
	require.True(t, isCaptureComplete(secondCapture), "second capture fixture must be complete")
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "qwen",
			Namespace: "team",
		},
	}
	annotationGroup := &v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "annotation-group"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data: map[string]string{
			"kernelcache": `{"enabled":true,"defaultMountType":"oci","defaultNodeGroup":"config-group"}`,
		},
	}

	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(capture, secondCapture, deployment, configMap, annotationGroup).
		WithStatusSubresource(capture, secondCapture).
		Build()
	reconciler := &KernelCacheReconciler{Client: k8sClient}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: capturedKernelCacheName(capture)}}

	if _, err := reconciler.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}

	kernelCache := &v1alpha1.KernelCache{}
	if err := k8sClient.Get(context.Background(), request.NamespacedName, kernelCache); err != nil {
		t.Fatal(err)
	}
	if kernelCache.Spec.NodeGroupRef.Name != "annotation-group" {
		t.Fatalf("expected annotation node group, got %q", kernelCache.Spec.NodeGroupRef.Name)
	}
	if kernelCache.Annotations[constants.KernelCacheNodeGroupSelectionSourceAnnotationKey] != "annotation" {
		t.Fatalf("expected annotation selection source, got %q", kernelCache.Annotations[constants.KernelCacheNodeGroupSelectionSourceAnnotationKey])
	}
	if kernelCache.Spec.MountType != v1alpha1.KernelCacheMountTypeOCI {
		t.Fatalf("expected oci mount type, got %q", kernelCache.Spec.MountType)
	}
	if kernelCache.Spec.Artifact.ImageReference != capture.Status.Artifact.ImageReference {
		t.Fatalf("expected artifact image %q, got %q", capture.Status.Artifact.ImageReference, kernelCache.Spec.Artifact.ImageReference)
	}
	require.Equal(t, capture.Status.Artifact.CachePaths, kernelCache.Spec.Artifact.CachePaths)
	require.Equal(t, []string{constants.KernelCacheImageFinalizer}, kernelCache.Finalizers,
		"a captured cache is created with the finalizer that deletes its image, so that none slips through")

	updatedCapture := &v1alpha1.KernelCacheCapture{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(capture), updatedCapture); err != nil {
		t.Fatal(err)
	}
	if updatedCapture.Status.KernelCacheRef == nil || updatedCapture.Status.KernelCacheRef.Name != kernelCache.Name {
		t.Fatalf("expected KernelCacheRef to point to %q, got %#v", kernelCache.Name, updatedCapture.Status.KernelCacheRef)
	}

	// With imagePolicy retain, a captured cache gets no finalizer.
	configMap.Data["kernelcache"] = `{"enabled":true,"defaultMountType":"oci","defaultNodeGroup":"config-group","registry":{"imagePolicy":"retain"}}`
	require.NoError(t, k8sClient.Update(context.Background(), configMap))

	// A result from another capture must create a new cache without changing the first capture.
	requests := reconciler.enqueueKCForCompletedKCC(context.Background(), secondCapture)
	if len(requests) != 1 || requests[0].Name == kernelCache.Name {
		t.Fatal("new artifact must enqueue a different cache")
	}
	if _, err := reconciler.Reconcile(context.Background(), requests[0]); err != nil {
		t.Fatal(err)
	}
	updatedSecondCapture := &v1alpha1.KernelCacheCapture{}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(secondCapture), updatedSecondCapture); err != nil {
		t.Fatal(err)
	}
	if updatedSecondCapture.Status.KernelCacheRef == nil || updatedSecondCapture.Status.KernelCacheRef.Name != requests[0].Name {
		t.Fatal("second capture must reference the new cache")
	}
	secondCache := &v1alpha1.KernelCache{}
	require.NoError(t, k8sClient.Get(context.Background(), requests[0].NamespacedName, secondCache))
	require.Empty(t, secondCache.Finalizers)
	if err := reconciler.reconcileCaptureKernelCacheRef(context.Background(), kernelCache); err != nil {
		t.Fatalf("old cache reconciliation must remain independent: %v", err)
	}
	if err := k8sClient.Get(context.Background(), client.ObjectKeyFromObject(capture), updatedCapture); err != nil {
		t.Fatal(err)
	}
	if updatedCapture.Status.KernelCacheRef == nil || updatedCapture.Status.KernelCacheRef.Name != kernelCache.Name {
		t.Fatal("first capture reference must remain unchanged")
	}
	if err := reconciler.reconcileCaptureKernelCache(context.Background(), requests[0]); err != nil {
		t.Fatal(err)
	}
	caches := &v1alpha1.KernelCacheList{}
	if err := k8sClient.List(context.Background(), caches); err != nil {
		t.Fatal(err)
	}
	if len(caches.Items) != 2 {
		t.Fatalf("expected two retained caches, got %d", len(caches.Items))
	}
}

func TestKernelCacheReconcilerAutomaticallySelectsUniqueNodeGroup(t *testing.T) {
	reconciler, k8sClient, capture, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"",
		"fallback",
		[]v1alpha1.KernelCacheNodeGroup{
			{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "cpu"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "cpu"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "fallback"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "other"}}},
		},
		map[string]string{"role": "gpu"},
	)

	_, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	cache := &v1alpha1.KernelCache{}
	require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, cache))
	require.Equal(t, "gpu", cache.Spec.NodeGroupRef.Name)
	require.Equal(t, "auto", cache.Annotations[constants.KernelCacheNodeGroupSelectionSourceAnnotationKey])
	require.NotNil(t, capture.Status.Artifact)
}

func TestCaptureMountTypeDefaultsToOCI(t *testing.T) {
	mountType, err := captureMountType(&kernelcacheconfig.KernelCacheConfig{})
	require.NoError(t, err)
	require.Equal(t, v1alpha1.KernelCacheMountTypeOCI, mountType)

	_, err = captureMountType(&kernelcacheconfig.KernelCacheConfig{DefaultMountType: "pvc"})
	require.EqualError(t, err, `invalid kernelcache.defaultMountType "pvc"`)
}

func TestKernelCacheReconcilerUsesDefaultWhenNoNodeGroupMatches(t *testing.T) {
	reconciler, k8sClient, _, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"",
		"fallback",
		[]v1alpha1.KernelCacheNodeGroup{
			{ObjectMeta: metav1.ObjectMeta{Name: "fallback"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "other"}}},
		},
		map[string]string{"role": "gpu"},
	)

	_, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	cache := &v1alpha1.KernelCache{}
	require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, cache))
	require.Equal(t, "fallback", cache.Spec.NodeGroupRef.Name)
	require.Equal(t, "default", cache.Annotations[constants.KernelCacheNodeGroupSelectionSourceAnnotationKey])
}

func TestKernelCacheReconcilerWaitsForProducerNodeAssignment(t *testing.T) {
	reconciler, k8sClient, capture, request := newCaptureNodeGroupHarness(t,
		"",
		"",
		"fallback",
		[]v1alpha1.KernelCacheNodeGroup{
			{ObjectMeta: metav1.ObjectMeta{Name: "fallback"}},
		},
		nil,
	)
	recorder := events.NewFakeRecorder(1)
	reconciler.Recorder = recorder

	_, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	err = k8sClient.Get(t.Context(), request.NamespacedName, &v1alpha1.KernelCache{})
	require.True(t, apierrors.IsNotFound(err))
	require.Nil(t, capture.Status.KernelCacheRef)
	event := requireRecordedEvent(t, recorder.Events)
	require.True(t, strings.Contains(event, "ProducerNodePending"), event)
}

func TestKernelCacheReconcilerSkipsAmbiguousNodeGroups(t *testing.T) {
	reconciler, k8sClient, capture, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"",
		"fallback",
		[]v1alpha1.KernelCacheNodeGroup{
			{ObjectMeta: metav1.ObjectMeta{Name: "gpu-a"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "gpu-b"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"zone": "east"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "fallback"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "other"}}},
		},
		map[string]string{"role": "gpu", "zone": "east"},
	)
	recorder := events.NewFakeRecorder(1)
	reconciler.Recorder = recorder

	result, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, result.RequeueAfter)
	err = k8sClient.Get(t.Context(), request.NamespacedName, &v1alpha1.KernelCache{})
	require.True(t, apierrors.IsNotFound(err))
	updatedCapture := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updatedCapture))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, updatedCapture.Status.Phase)
	event := requireRecordedEvent(t, recorder.Events)
	require.True(t, strings.Contains(event, "AmbiguousNodeGroup"), event)
	require.True(t, strings.Contains(event, "gpu-a, gpu-b"), event)
}

func TestKernelCacheReconcilerDoesNotFallbackForInvalidRequestedNodeGroup(t *testing.T) {
	reconciler, k8sClient, _, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"100%missing",
		"fallback",
		[]v1alpha1.KernelCacheNodeGroup{
			{ObjectMeta: metav1.ObjectMeta{Name: "fallback"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
		},
		map[string]string{"role": "gpu"},
	)
	recorder := events.NewFakeRecorder(1)
	reconciler.Recorder = recorder

	_, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	err = k8sClient.Get(t.Context(), request.NamespacedName, &v1alpha1.KernelCache{})
	require.True(t, apierrors.IsNotFound(err))
	event := requireRecordedEvent(t, recorder.Events)
	require.Equal(t, `Warning InvalidRequestedNodeGroup KernelCacheNodeGroup "100%missing" was not found`, event)
}

func TestNodeGroupChangeRequeuesUnboundCompletedCapture(t *testing.T) {
	reconciler, _, capture, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"",
		"",
		nil,
		map[string]string{"role": "gpu"},
	)

	requests := reconciler.enqueueKCsOnNodeGroupChange(t.Context(), &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
	})
	require.Contains(t, requests, request)
	require.Nil(t, capture.Status.KernelCacheRef)
}

func TestNodeChangeRequeuesCaptureAssignedToThatNode(t *testing.T) {
	reconciler, _, _, request := newCaptureNodeGroupHarness(t,
		"gpu-node",
		"",
		"",
		nil,
		map[string]string{"role": "gpu"},
	)

	requests := reconciler.enqueueKCsOnNodeChange(t.Context(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node"},
	})
	require.Contains(t, requests, request)

	requests = reconciler.enqueueKCsOnNodeChange(t.Context(), &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "other-node"},
	})
	require.NotContains(t, requests, request)
}

func requireRecordedEvent(t *testing.T, events <-chan string) string {
	t.Helper()
	select {
	case event := <-events:
		return event
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for recorder event")
		return ""
	}
}

// A runtime that compiles the same files again gives the same image. When the identity changed since,
// such as by an upgrade, the capture gets a KernelCache of its own next to the one that has the image.
func TestSameImageForAnotherIdentityGetsItsOwnKernelCache(t *testing.T) {
	reconciler, k8sClient, capture, request := newCaptureNodeGroupHarness(t, "", "gpu", "", gpuNodeGroup(), nil)
	reconcileCapture(t, reconciler, capture)
	earlier := &v1alpha1.KernelCache{}
	require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, earlier))

	// The next Pod captures again.
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
	capture.Status.KernelCacheRef = nil
	capture.Status.Artifact.Identity.Footprints.CompatibilityFootprint = "sha256:" + strings.Repeat("b", 64)
	require.NoError(t, k8sClient.Status().Update(t.Context(), capture))
	reconcileCapture(t, reconciler, capture)

	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
	require.NotNil(t, capture.Status.KernelCacheRef)
	require.NotEqual(t, earlier.Name, capture.Status.KernelCacheRef.Name)
	own := &v1alpha1.KernelCache{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: capture.Status.KernelCacheRef.Name}, own))
	require.Equal(t, *capture.Status.Artifact, own.Spec.Artifact)

	// Deleting either brings neither back.
	for _, kernelCache := range []*v1alpha1.KernelCache{earlier, own} {
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(kernelCache), kernelCache))
		kernelCache.Finalizers = nil
		require.NoError(t, k8sClient.Update(t.Context(), kernelCache))
		require.NoError(t, k8sClient.Delete(t.Context(), kernelCache))
		require.NoError(t, reconciler.reconcileCaptureKernelCache(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(kernelCache)}))
		require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKeyFromObject(kernelCache), kernelCache)))
	}
}

// The name of a KernelCache keeps only the start of its capture's name, which two revisions of a
// workload with a long name share. When both give the same image, each still gets its KernelCache: its
// own, or the same one when they also have the same identity.
func TestSameImageOfTwoRevisionsGivesBothAKernelCache(t *testing.T) {
	for _, workloadName := range []string{"vllm-qwen3", "vllm-qwen3-235b-a22b-instruct-prod"} {
		for name, sameIdentity := range map[string]bool{"two identities": false, "one identity": true} {
			t.Run(workloadName+", "+name, func(t *testing.T) {
				reconciler, k8sClient, first, _ := newCaptureNodeGroupHarness(t, "", "gpu", "", gpuNodeGroup(), nil)
				require.NoError(t, k8sClient.Delete(t.Context(), first))
				captures := make([]*v1alpha1.KernelCacheCapture, 0, 2)
				for index, revision := range []string{"5d8c7f9b6a", "7c9d8e5f4b"} {
					capture := first.DeepCopy()
					capture.ResourceVersion = ""
					capture.Name = constants.KernelCacheCaptureRevisionName(workloadName, revision, "Tesla T4")
					if !sameIdentity {
						capture.Status.Artifact.Identity.Footprints.CompatibilityFootprint = "sha256:" + strings.Repeat(string(rune('b'+index)), 64)
					}
					status := *capture.Status.DeepCopy()
					require.NoError(t, k8sClient.Create(t.Context(), capture))
					capture.Status = status
					require.NoError(t, k8sClient.Status().Update(t.Context(), capture))
					captures = append(captures, capture)
				}
				for _, capture := range captures {
					reconcileCapture(t, reconciler, capture)
				}
				for _, capture := range captures {
					require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
					require.NotNil(t, capture.Status.KernelCacheRef, "%s has a KernelCache", capture.Name)
					kernelCache := &v1alpha1.KernelCache{}
					require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: capture.Status.KernelCacheRef.Name}, kernelCache))
					require.Equal(t, *capture.Status.Artifact, kernelCache.Spec.Artifact)
				}
			})
		}
	}
}

// Up to 0.7.0 the hash in the name of a KernelCache was that of its image. A capture keeps the
// KernelCache that it has.
func TestCaptureKeepsTheKernelCacheOfAnEarlierRelease(t *testing.T) {
	reconciler, k8sClient, capture, _ := newCaptureNodeGroupHarness(t, "", "gpu", "", gpuNodeGroup(), nil)
	hash := sha256.Sum256([]byte(capture.Status.Artifact.ImageReference))
	earlier := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("model-%x", hash[:12]), Namespace: "team"},
		Spec:       v1alpha1.KernelCacheSpec{Artifact: *capture.Status.Artifact, NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"}},
	}
	require.NoError(t, k8sClient.Create(t.Context(), earlier))
	capture.Status.KernelCacheRef = &v1alpha1.NamespacedName{Namespace: "team", Name: earlier.Name}
	require.NoError(t, k8sClient.Status().Update(t.Context(), capture))

	reconcileCapture(t, reconciler, capture)
	kernelCaches := &v1alpha1.KernelCacheList{}
	require.NoError(t, k8sClient.List(t.Context(), kernelCaches))
	require.Len(t, kernelCaches.Items, 1)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), capture))
	require.Equal(t, earlier.Name, capture.Status.KernelCacheRef.Name)

	// Somebody deletes it: the capture says so, and the next Pod captures again.
	require.NoError(t, k8sClient.Delete(t.Context(), earlier))
	recorder := events.NewFakeRecorder(1)
	reconciler.Recorder = recorder
	require.NoError(t, reconciler.reconcileCaptureKernelCache(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(earlier)}))
	require.Contains(t, requireRecordedEvent(t, recorder.Events), "KernelCacheDeleted")
}

func gpuNodeGroup() []v1alpha1.KernelCacheNodeGroup {
	return []v1alpha1.KernelCacheNodeGroup{
		{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
	}
}

// reconcileCapture reconciles what a change of the capture brings up, until nothing should be left.
func reconcileCapture(t *testing.T, reconciler *KernelCacheReconciler, capture *v1alpha1.KernelCacheCapture) {
	t.Helper()
	for range 3 {
		for _, request := range reconciler.enqueueKCForCompletedKCC(t.Context(), capture) {
			_, err := reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
		}
	}
}

func newCaptureNodeGroupHarness(
	t *testing.T,
	nodeName string,
	requestedNodeGroup string,
	defaultNodeGroup string,
	groups []v1alpha1.KernelCacheNodeGroup,
	nodeLabels map[string]string,
) (*KernelCacheReconciler, client.Client, *v1alpha1.KernelCacheCapture, ctrl.Request) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	image := "registry.example.com/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "model-capture", Namespace: "team", Generation: 1},
		Spec:       v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "model"}},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase:         v1alpha1.KernelCacheCapturePhaseComplete,
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod", NodeName: nodeName, RequestedNodeGroup: requestedNodeGroup},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultSucceededState,
				runtimeResultImageReferenceKey:   image,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
			Artifact: &v1alpha1.KernelCacheArtifact{
				ImageReference: image,
				CachePaths: []v1alpha1.KernelCachePath{{
					ContainerName: "localmodelcache-container", ContainerPath: "/tmp/vllm", OCIPath: "io.vllm.cache",
				}},
			},
			Signing: &v1alpha1.KernelCacheSigningStatus{Mode: "none", State: v1alpha1.KernelCacheArtifactSecurityStateSkipped},
			Conditions: []metav1.Condition{{
				Type:               kernelCacheCaptureReadyConditionType,
				Status:             metav1.ConditionTrue,
				ObservedGeneration: 1,
			}},
		},
	}
	require.True(t, isCaptureComplete(capture), "capture fixture must be complete")
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"defaultMountType":"oci","defaultNodeGroup":"` + defaultNodeGroup + `"}`},
	}
	objects := []client.Object{capture, configMap}
	if nodeName != "" {
		objects = append(objects, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: nodeLabels}})
	}
	for index := range groups {
		objects = append(objects, &groups[index])
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(capture, &v1alpha1.KernelCache{}).Build()
	reconciler := &KernelCacheReconciler{Client: k8sClient, Reader: k8sClient}
	request := ctrl.Request{NamespacedName: client.ObjectKey{Namespace: capture.Namespace, Name: capturedKernelCacheName(capture)}}
	return reconciler, k8sClient, capture, request
}
