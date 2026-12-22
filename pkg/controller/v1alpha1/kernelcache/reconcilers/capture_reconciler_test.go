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
	"encoding/json"
	"strings"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/stretchr/testify/require"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
	kernelcachetypes "github.com/talt5/localmodelcache/pkg/kernelcache/types"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

func TestCapturePodPredicate(t *testing.T) {
	pred := capturePodPredicate()
	relevant := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Labels: map[string]string{constants.KernelCacheWorkloadLabelKey: "model"},
	}}
	unrelated := &corev1.Pod{}

	if !pred.Create(event.CreateEvent{Object: relevant}) {
		t.Fatal("expected a kernel cache workload Pod to pass the predicate")
	}
	if pred.Create(event.CreateEvent{Object: unrelated}) {
		t.Fatal("did not expect an unrelated Pod to pass the predicate")
	}
	if !pred.Update(event.UpdateEvent{ObjectOld: relevant, ObjectNew: relevant.DeepCopy()}) {
		t.Fatal("expected a kernel cache workload Pod update to pass the predicate")
	}
	if pred.Update(event.UpdateEvent{ObjectOld: relevant, ObjectNew: unrelated}) {
		t.Fatal("did not expect an update whose new Pod has no workload label to pass the predicate")
	}
	if pred.Generic(event.GenericEvent{Object: unrelated}) {
		t.Fatal("did not expect an unrelated generic event to pass the predicate")
	}
}

func newCaptureClientWithStatusConflict(
	scheme *runtime.Scheme,
	capture *v1alpha1.KernelCacheCapture,
	onConflict func(context.Context, client.Client, *v1alpha1.KernelCacheCapture) error,
) client.WithWatch {
	conflicted := false
	return fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).
		WithInterceptorFuncs(interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, object client.Object, options ...client.SubResourceUpdateOption) error {
				if subResource != "status" || conflicted {
					return c.SubResource(subResource).Update(ctx, object, options...)
				}
				conflicted = true
				current := &v1alpha1.KernelCacheCapture{}
				if err := c.Get(ctx, client.ObjectKeyFromObject(object), current); err != nil {
					return err
				}
				if err := onConflict(ctx, c, current); err != nil {
					return err
				}
				return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "kernelcachecaptures"}, object.GetName(), nil)
			},
		}).Build()
}

func TestCompleteCaptureStatusIncludesPodRuntimeConfigFactors(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))

	modelHash := "sha256:" + strings.Repeat("a", 64)
	runtimeInfo, err := json.Marshal(map[string]string{
		runtimeInfoModelURIHashKey: modelHash,
		runtimeInfoCommandHashKey:  cacheidentity.HashStrings([]string{"vllm", "--dtype", "bfloat16"}),
		runtimeInfoArgsHashKey:     cacheidentity.HashStrings([]string{"--max-model-len=4096"}),
	})
	require.NoError(t, err)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-pod",
			Namespace: "team",
			Labels:    map[string]string{constants.KernelCacheWorkloadLabelKey: "model"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:    "localmodelcache-container",
			Image:   "registry.example/vllm@sha256:" + strings.Repeat("b", 64),
			Command: []string{"vllm", "--dtype", "bfloat16"},
			Args:    []string{"--max-model-len=4096"},
			Env: []corev1.EnvVar{
				{Name: "VLLM_USE_AOT_COMPILE", Value: "true"},
				{Name: "VLLM_CACHE_ROOT", Value: "/runtime/vllm"},
			},
		}}},
	}
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "model"},
			CachePaths: []v1alpha1.KernelCachePath{{
				ContainerName: "localmodelcache-container", OCIPath: "io.vllm.cache",
			}},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{RuntimeResult: map[string]string{
			runtimeResultImageReferenceKey: "registry.example/cache@sha256:" + strings.Repeat("c", 64),
			runtimeResultRuntimeInfoKey:    string(runtimeInfo),
			runtimeResultSourcePodNameKey:  pod.Name,
		}},
	}

	client := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: client}
	status := v1alpha1.KernelCacheCaptureStatus{}
	err = reconciler.completeCaptureStatus(t.Context(), &status, capture)
	require.NoError(t, err)
	require.NotNil(t, status.Artifact)
	require.Equal(t, "/runtime/vllm", status.Artifact.CachePaths[0].ContainerPath)
	require.Equal(t, "bfloat16", status.Artifact.Identity.Factors[cacheidentity.DTypeFactor])
	require.Equal(t, "4096", status.Artifact.Identity.Factors[cacheidentity.MaxModelLenFactor])
	require.Equal(t, "true", status.Artifact.Identity.Factors["env.VLLM_USE_AOT_COMPILE"])
	require.Empty(t, status.Artifact.GPUModel)

	// The cache names the GPU that its kernels were compiled on.
	capture.Spec.GPUModel = "Tesla T4"
	pod.Status = linkerStatus(gpumodel.Decision{GPUModel: "Tesla T4", Identified: true})
	require.NoError(t, client.Status().Update(t.Context(), pod))
	status = v1alpha1.KernelCacheCaptureStatus{}
	require.NoError(t, reconciler.completeCaptureStatus(t.Context(), &status, capture))
	require.Equal(t, "Tesla T4", status.Artifact.GPUModel)

	// A result of a Pod on another GPU never becomes the cache of this one.
	pod.Status = linkerStatus(gpumodel.Decision{GPUModel: "NVIDIA L4", Identified: true})
	require.NoError(t, client.Status().Update(t.Context(), pod))
	status = v1alpha1.KernelCacheCaptureStatus{}
	require.ErrorContains(t, reconciler.completeCaptureStatus(t.Context(), &status, capture), "NVIDIA L4")
	require.Nil(t, status.Artifact)

	// A cache made without a GPU names its CPU, and only a Pod on that CPU completes its capture.
	capture.Spec.GPUModel = ""
	capture.Spec.CPUModel = "AMD EPYC 7R32"
	pod.Status = linkerStatus(gpumodel.Decision{CPUModel: "AMD EPYC 7R32", Identified: true})
	require.NoError(t, client.Status().Update(t.Context(), pod))
	status = v1alpha1.KernelCacheCaptureStatus{}
	require.NoError(t, reconciler.completeCaptureStatus(t.Context(), &status, capture))
	require.Equal(t, "AMD EPYC 7R32", status.Artifact.CPUModel)
	require.Empty(t, status.Artifact.GPUModel)

	pod.Status = linkerStatus(gpumodel.Decision{CPUModel: "Intel(R) Xeon(R) Platinum 8488C", Identified: true})
	require.NoError(t, client.Status().Update(t.Context(), pod))
	status = v1alpha1.KernelCacheCaptureStatus{}
	require.ErrorContains(t, reconciler.completeCaptureStatus(t.Context(), &status, capture), "the CPU Intel(R) Xeon(R) Platinum 8488C")
	require.Nil(t, status.Artifact)
}

// The spec of a capture that the controller made has the cache path of the first Pod that captured.
// The cache is recorded with the path of the Pod that it is from. A capture that you made keeps its
// own.
func TestCaptureRecordsTheCachePathOfItsPod(t *testing.T) {
	first := []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"}}
	later := []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/home/app/.cache/vllm", OCIPath: "io.vllm.cache"}}
	encoded, err := json.Marshal(later)
	require.NoError(t, err)
	result := map[string]string{runtimeResultCachePathsKey: string(encoded)}
	generated := map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}
	for name, test := range map[string]struct {
		labels map[string]string
		spec   []v1alpha1.KernelCachePath
		result map[string]string
		want   []v1alpha1.KernelCachePath
	}{
		"the controller's":                       {labels: generated, spec: first, result: result, want: later},
		"the controller's, with an older result": {labels: generated, spec: first, want: first},
		"yours":                                  {spec: first, result: result, want: first},
		"yours, without paths":                   {result: result, want: later},
	} {
		t.Run(name, func(t *testing.T) {
			capture := &v1alpha1.KernelCacheCapture{ObjectMeta: metav1.ObjectMeta{Labels: test.labels}, Spec: v1alpha1.KernelCacheCaptureSpec{CachePaths: test.spec}}
			paths, err := captureCachePaths(capture, test.result)
			require.NoError(t, err)
			require.Equal(t, test.want, paths)
		})
	}
}

func TestGeneratedCapturePodRequiresRevisionLabel(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:      "model-pod",
		Namespace: "team",
		Labels:    map[string]string{constants.KernelCacheWorkloadLabelKey: "model"},
	}}
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-kcc-abc123",
			Namespace: "team",
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: "model",
		}},
	}

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.capturePod(t.Context(), capture, map[string]string{
		runtimeResultSourcePodNameKey: pod.Name,
	})
	require.EqualError(t, err, "generated capture Pod revision label is required")
}

func TestSuccessfulCaptureWithMissingProducerFailsWithoutArtifact(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	modelHash := "sha256:" + strings.Repeat("a", 64)
	runtimeInfo, err := json.Marshal(map[string]string{runtimeInfoModelURIHashKey: modelHash})
	require.NoError(t, err)
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef:  v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "model"},
			CachePaths: []v1alpha1.KernelCachePath{{ContainerName: "localmodelcache-container", ContainerPath: "/runtime/vllm", OCIPath: "io.vllm.cache"}},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "missing-pod"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultSucceededState,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "missing-pod",
				runtimeResultImageReferenceKey:   "registry.example/cache@sha256:" + strings.Repeat("b", 64),
				runtimeResultRuntimeInfoKey:      string(runtimeInfo),
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err = reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, updated.Status.Phase)
	require.Nil(t, updated.Status.Artifact)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, kernelCacheCaptureReasonProducerGone, condition.Reason)
}

func TestClaimCaptureClearsTheLastSession(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capturedSize := int64(42)
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "capture",
			Namespace: "team",
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession:          &v1alpha1.KernelCacheCaptureSession{ID: "old-session", PodName: "old-pod"},
			RuntimeResult:          map[string]string{runtimeResultStateKey: runtimeResultSucceededState},
			Phase:                  v1alpha1.KernelCacheCapturePhaseFailed,
			CapturedCacheSizeBytes: &capturedSize,
			Conditions: []metav1.Condition{{
				Type:   kernelCacheCaptureReadyConditionType,
				Status: metav1.ConditionFalse,
				Reason: kernelCacheCaptureReasonProducerGone,
			}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).Build()

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "new-pod", Namespace: "team"}, Spec: corev1.PodSpec{NodeName: "node"}}
	reopened, err := claimCapture(t.Context(), k8sClient, k8sClient, client.ObjectKeyFromObject(capture), pod, nil)
	require.NoError(t, err)
	require.NotNil(t, reopened)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, reopened.Status.Phase)
	require.Equal(t, "new-pod", reopened.Status.ActiveSession.PodName)
	require.NotEqual(t, "old-session", reopened.Status.ActiveSession.ID)
	require.Equal(t, runtimeResultCapturingState, reopened.Status.RuntimeResult[runtimeResultStateKey])
	require.Equal(t, reopened.Status.ActiveSession.ID, reopened.Status.RuntimeResult[runtimeResultCaptureSessionIDKey])
	require.Nil(t, reopened.Status.Artifact)
	require.Nil(t, reopened.Status.KernelCacheRef)
	require.Nil(t, reopened.Status.Signing)
	require.Nil(t, reopened.Status.CapturedAt)
	require.Nil(t, reopened.Status.CapturedCacheSizeBytes)
	condition := meta.FindStatusCondition(reopened.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, kernelCacheCaptureReasonCapturing, condition.Reason)
}

func TestKernelCacheCaptureReconcilerDoesNotCreateDefaultCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"}}`},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment, configMap).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	captures := &v1alpha1.KernelCacheCaptureList{}
	require.NoError(t, k8sClient.List(t.Context(), captures, client.InNamespace(deployment.Namespace)))
	require.Empty(t, captures.Items)
}

func TestCaptureRuntimeResultSetsWaitingForWorkloadPhase(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultWaitingForWorkloadState,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}

	_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)
	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseWaitingForWorkload, updated.Status.Phase)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, kernelCacheCaptureReasonWaitingForWorkload, condition.Reason)
}

func TestUnknownRuntimeResultFailsCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
			Phase:         v1alpha1.KernelCacheCapturePhaseCapturing,
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            "Unknown",
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
			Artifact:       &v1alpha1.KernelCacheArtifact{ImageReference: "registry.example/cache:stale"},
			KernelCacheRef: &v1alpha1.NamespacedName{Namespace: "team", Name: "stale-cache"},
			Signing:        &v1alpha1.KernelCacheSigningStatus{},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}

	_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, updated.Status.Phase)
	require.Nil(t, updated.Status.Artifact)
	require.Nil(t, updated.Status.KernelCacheRef)
	require.Nil(t, updated.Status.Signing)
	require.Equal(t, "Unknown", updated.Status.RuntimeResult[runtimeResultStateKey])
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, kernelCacheCaptureReasonInvalidResult, condition.Reason)
	require.Equal(t, `unsupported runtime result state "Unknown"`, condition.Message)
}

func TestUnknownRuntimeResultWithMissingSourcePodFailsCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseCapturing,
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            "Unknown",
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "missing-pod",
			},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).
		WithObjects(capture).WithStatusSubresource(capture).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}

	_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, updated.Status.Phase)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, kernelCacheCaptureReasonInvalidResult, condition.Reason)
}

func TestTerminalCaptureIgnoresLateRuntimeResult(t *testing.T) {
	for _, phase := range []v1alpha1.KernelCacheCapturePhase{
		v1alpha1.KernelCacheCapturePhaseComplete,
		v1alpha1.KernelCacheCapturePhaseUnchanged,
		v1alpha1.KernelCacheCapturePhaseFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			capture := &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
				Status: v1alpha1.KernelCacheCaptureStatus{
					Phase:         phase,
					ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
					RuntimeResult: map[string]string{
						runtimeResultStateKey:            runtimeResultWaitingForWorkloadState,
						runtimeResultCaptureSessionIDKey: "session",
						runtimeResultSourcePodNameKey:    "model-pod",
					},
					Conditions: []metav1.Condition{{
						Type:   kernelCacheCaptureReadyConditionType,
						Status: metav1.ConditionFalse,
						Reason: kernelCacheCaptureReasonProducerGone,
					}},
				},
			}
			before := capture.Status.DeepCopy()
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(capture).WithStatusSubresource(capture).Build()
			reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}

			_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
			require.NoError(t, err)

			updated := &v1alpha1.KernelCacheCapture{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
			require.Equal(t, *before, updated.Status)
		})
	}
}

func TestCaptureRuntimeResultRetriesAfterSessionBackfill(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultWaitingForWorkloadState,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
		},
	}
	k8sClient := newCaptureClientWithStatusConflict(scheme, capture, func(ctx context.Context, c client.Client, current *v1alpha1.KernelCacheCapture) error {
		current.Status.ActiveSession.NodeName = "gpu-node"
		return c.Status().Update(ctx, current)
	})
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, "gpu-node", updated.Status.ActiveSession.NodeName)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseWaitingForWorkload, updated.Status.Phase)
}

func TestCaptureRuntimeResultIgnoresSupersededSession(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session-a", PodName: "pod-a"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultWaitingForWorkloadState,
				runtimeResultCaptureSessionIDKey: "session-a",
				runtimeResultSourcePodNameKey:    "pod-a",
			},
		},
	}
	k8sClient := newCaptureClientWithStatusConflict(scheme, capture, func(ctx context.Context, c client.Client, current *v1alpha1.KernelCacheCapture) error {
		current.Status.ActiveSession = &v1alpha1.KernelCacheCaptureSession{ID: "session-b", PodName: "pod-b"}
		current.Status.RuntimeResult = nil
		return c.Status().Update(ctx, current)
	})
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, "session-b", updated.Status.ActiveSession.ID)
	require.Nil(t, updated.Status.RuntimeResult)
	require.Equal(t, v1alpha1.KernelCacheCapturePhasePending, updated.Status.Phase)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, kernelCacheCaptureReasonPending, condition.Reason)
}

func TestCaptureRuntimeResultHandlesDeletedCaptureDuringRetry(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultWaitingForWorkloadState,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
		},
	}
	k8sClient := newCaptureClientWithStatusConflict(scheme, capture, func(ctx context.Context, c client.Client, current *v1alpha1.KernelCacheCapture) error {
		return c.Delete(ctx, current)
	})
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	current, err := reconciler.reconcileRuntimeResult(t.Context(), capture)
	require.NoError(t, err)
	require.Nil(t, current)
}

func TestKernelCacheCaptureReconcilerProcessesEveryCaptureForDeployment(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"}}`},
	}
	first := completedUnsignedCapture("model-capture-first", deployment)
	second := completedUnsignedCapture("model-capture-second", deployment)
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, first, second).
		WithStatusSubresource(first, second).
		Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	for _, capture := range []*v1alpha1.KernelCacheCapture{first, second} {
		updated := &v1alpha1.KernelCacheCapture{}
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
		require.NotNil(t, updated.Status.Signing, "capture %s was not processed", capture.Name)
		require.Equal(t, v1alpha1.KernelCacheArtifactSecurityStateSkipped, updated.Status.Signing.State)
	}
}

func TestGeneratedUnchangedCaptureIsDeletedWhenProducerPodIsGone(t *testing.T) {
	deployment, configMap, capture := unchangedCaptureFixture()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, capture).
		WithStatusSubresource(capture).
		Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	err = k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), &v1alpha1.KernelCacheCapture{})
	require.True(t, apierrors.IsNotFound(err))
}

func TestGeneratedCaptureDeleteDoesNotDeleteReplacement(t *testing.T) {
	deployment, configMap, capture := unchangedCaptureFixture()
	capture.UID = types.UID("capture-old")
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))

	replaced := false
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, capture).
		WithStatusSubresource(capture).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.DeleteOption) error {
				current := &v1alpha1.KernelCacheCapture{}
				require.NoError(t, c.Get(ctx, client.ObjectKeyFromObject(object), current))
				replacement := current.DeepCopy()
				replacement.UID = types.UID("capture-replacement")
				replacement.ResourceVersion = ""
				require.NoError(t, c.Delete(ctx, current))
				require.NoError(t, c.Create(ctx, replacement))
				replaced = true

				deleteOptions := client.DeleteOptions{}
				deleteOptions.ApplyOptions(options)
				if deleteOptions.Preconditions == nil || deleteOptions.Preconditions.UID == nil ||
					*deleteOptions.Preconditions.UID != current.UID {
					return c.Delete(ctx, replacement)
				}
				return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.SchemeGroupVersion.Group, Resource: "kernelcachecaptures"}, object.GetName(), nil)
			},
		}).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.True(t, replaced)
	require.Error(t, err)
	require.True(t, apierrors.IsConflict(err))

	remaining := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), remaining))
	require.Equal(t, types.UID("capture-replacement"), remaining.UID)
}

func TestGeneratedUnchangedCaptureIsRetainedWhileProducerPodIsLive(t *testing.T) {
	deployment, configMap, capture := unchangedCaptureFixture()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-pod",
			Namespace: deployment.Namespace,
			Labels: map[string]string{
				constants.KernelCacheWorkloadLabelKey: deployment.Name,
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, capture, pod).
		WithStatusSubresource(capture).
		Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseUnchanged, updated.Status.Phase)
	updatedPod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(pod), updatedPod))
	require.Empty(t, updatedPod.Annotations)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, kernelCacheCaptureReasonUnchanged, condition.Reason)
}

func TestCompletedCaptureDoesNotPatchProducerPod(t *testing.T) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"}}`},
	}
	capture := completedUnsignedCapture("model-capture", deployment)
	capture.Status.ActiveSession = &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-pod",
			Namespace: deployment.Namespace,
			Labels:    map[string]string{constants.KernelCacheWorkloadLabelKey: deployment.Name},
		},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, capture, pod).
		WithStatusSubresource(capture).
		Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	updatedPod := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(pod), updatedPod))
	require.Empty(t, updatedPod.Annotations)
}

func TestGeneratedInProgressCaptureHandlesMissingProducerByPolicy(t *testing.T) {
	for _, test := range []struct {
		name       string
		policy     string
		wantDelete bool
	}{
		{name: "retains by default"},
		{name: "deletes when configured", policy: "delete", wantDelete: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			deployment, configMap, capture := unchangedCaptureFixture()
			capture.Status.RuntimeResult = nil
			capture.Status.Phase = v1alpha1.KernelCacheCapturePhaseCapturing
			if test.policy != "" {
				configMap.Data["kernelcache"] = `{"enabled":true,"abandonedCapturePolicy":"` + test.policy + `","artifactSecurity":{"mode":"none"}}`
			}
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(deployment, configMap, capture).
				WithStatusSubresource(capture).
				Build()
			reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
			require.NoError(t, err)

			updated := &v1alpha1.KernelCacheCapture{}
			err = k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated)
			if test.wantDelete {
				require.True(t, apierrors.IsNotFound(err))
				return
			}
			require.NoError(t, err)
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, updated.Status.Phase)
			condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
			require.NotNil(t, condition)
			require.Equal(t, kernelCacheCaptureReasonProducerGone, condition.Reason)
		})
	}
}

func TestUserManagedUnchangedCaptureIsRetained(t *testing.T) {
	deployment, configMap, capture := unchangedCaptureFixture()
	capture.Labels = nil
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	k8sClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(deployment, configMap, capture).
		WithStatusSubresource(capture).
		Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
	require.NoError(t, err)

	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseUnchanged, updated.Status.Phase)
	condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, kernelCacheCaptureReasonUnchanged, condition.Reason)
}

func TestGeneratedFailedCaptureIsRetained(t *testing.T) {
	for reason, want := range map[string]string{
		"":                                  kernelCacheCaptureReasonFailed,
		kernelCacheCaptureReasonFailed:      kernelCacheCaptureReasonFailed,
		kernelCacheCaptureReasonNoKernels:   kernelCacheCaptureReasonNoKernels,
		kernelCacheCaptureReasonTooLarge:    kernelCacheCaptureReasonTooLarge,
		"SomethingTheControllerDoesNotKnow": kernelCacheCaptureReasonFailed,
	} {
		t.Run(reason, func(t *testing.T) {
			deployment, configMap, capture := unchangedCaptureFixture()
			capture.Status.RuntimeResult[runtimeResultStateKey] = runtimeResultFailedState
			if reason != "" {
				capture.Status.RuntimeResult[runtimeResultReasonKey] = reason
			}
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			require.NoError(t, rbacv1.AddToScheme(scheme))
			require.NoError(t, v1alpha1.AddToScheme(scheme))
			require.NoError(t, appsv1.AddToScheme(scheme))
			k8sClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(deployment, configMap, capture).
				WithStatusSubresource(capture).
				Build()
			reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(deployment)})
			require.NoError(t, err)

			updated := &v1alpha1.KernelCacheCapture{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, updated.Status.Phase)
			condition := meta.FindStatusCondition(updated.Status.Conditions, kernelCacheCaptureReadyConditionType)
			require.NotNil(t, condition)
			require.Equal(t, want, condition.Reason)
		})
	}
}

func unchangedCaptureFixture() (*appsv1.Deployment, *corev1.ConfigMap, *v1alpha1.KernelCacheCapture) {
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"},
	}
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"artifactSecurity":{"mode":"none"}}`},
	}
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "model-kcc-669889f77f",
			Namespace: deployment.Namespace,
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: deployment.Name,
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase:         v1alpha1.KernelCacheCapturePhaseCapturing,
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{ID: "session", PodName: "model-pod"},
			RuntimeResult: map[string]string{
				runtimeResultStateKey:            runtimeResultUnchangedState,
				runtimeResultCaptureSessionIDKey: "session",
				runtimeResultSourcePodNameKey:    "model-pod",
			},
		},
	}
	return deployment, configMap, capture
}

func completedUnsignedCapture(name string, deployment *appsv1.Deployment) *v1alpha1.KernelCacheCapture {
	image := "registry.example.com/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	return &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: deployment.Namespace},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: deployment.Name,
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete,
			RuntimeResult: map[string]string{
				runtimeResultStateKey:          runtimeResultSucceededState,
				runtimeResultImageReferenceKey: image,
			},
			Artifact: &v1alpha1.KernelCacheArtifact{ImageReference: image},
			Conditions: []metav1.Condition{{
				Type: kernelCacheCaptureReadyConditionType, Status: metav1.ConditionTrue,
			}},
		},
	}
}

func TestCaptureSigningIsSkippedInNoneMode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	image := "registry.example.com/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase: v1alpha1.KernelCacheCapturePhaseComplete,
			RuntimeResult: map[string]string{
				runtimeResultStateKey:          runtimeResultSucceededState,
				runtimeResultImageReferenceKey: image,
			},
			Artifact: &v1alpha1.KernelCacheArtifact{ImageReference: image},
			Conditions: []metav1.Condition{{
				Type:   kernelCacheCaptureReadyConditionType,
				Status: metav1.ConditionTrue,
			}},
		},
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capture).WithStatusSubresource(capture).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}
	config := &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: string(kernelcachetypes.ModeDisabled)}}

	signAgain, err := reconciler.reconcileArtifactSigning(t.Context(), capture, config)
	require.NoError(t, err)
	require.False(t, signAgain)
	updated := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(capture), updated))
	require.NotNil(t, updated.Status.Signing)
	require.Equal(t, v1alpha1.KernelCacheArtifactSecurityStateSkipped, updated.Status.Signing.State)
	require.True(t, isCaptureComplete(updated))
}

// A capture that ended takes the access of the Pod that made it, on every change of its workload. A
// later Pod with the same name, such as one of the next revision of a LeaderWorkerSet, keeps its own:
// it may be capturing with it.
func TestCleanupCaptureIdentitiesRevokesPodAccess(t *testing.T) {
	created := time.Now().Truncate(time.Second)
	for name, test := range map[string]struct {
		result  map[string]string
		revoked bool
	}{
		"the Pod that captured": {result: map[string]string{runtimeResultSourcePodUIDKey: "pod-uid"}, revoked: true},
		"a later Pod":           {result: map[string]string{runtimeResultSourcePodUIDKey: "earlier-uid"}},
		// The results of 0.7.0 have no UID.
		"the Pod that captured, with 0.7.0": {result: map[string]string{runtimeResultStartedAtKey: created.Add(time.Hour).UTC().Format(time.RFC3339)}, revoked: true},
		"a later Pod than one of 0.7.0":     {result: map[string]string{runtimeResultStartedAtKey: created.Add(-time.Hour).UTC().Format(time.RFC3339)}},
		"a result without either":           {revoked: true},
	} {
		t.Run(name, func(t *testing.T) { testRevokesPodAccess(t, test.result, created, test.revoked) })
	}
}

func testRevokesPodAccess(t *testing.T, result map[string]string, created time.Time, revoked bool) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, rbacv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "capture",
			Namespace: "team",
			UID:       types.UID("capture-uid"),
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase:         v1alpha1.KernelCacheCapturePhaseComplete,
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{PodName: "capture-pod"},
			RuntimeResult: result,
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "capture-pod", Namespace: "team", UID: types.UID("pod-uid"), CreationTimestamp: metav1.NewTime(created),
		Annotations: map[string]string{registryauth.AccessSecretAnnotation: "mcv-registry-capture", reporter.AccessSecretAnnotation: "kernel-cache-reporter-session"},
	}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "mcv-registry-capture", Namespace: "team", UID: types.UID("secret-uid"),
		Labels: map[string]string{registryauth.ManagedLabel: "true"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
			pod, corev1.SchemeGroupVersion.WithKind("Pod"),
		)},
	}}
	reporterSecret := secret.DeepCopy()
	reporterSecret.Name = "kernel-cache-reporter-session"
	reporterSecret.Labels = map[string]string{reporter.ManagedLabel: "true"}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capture, pod, secret, reporterSecret).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	require.NoError(t, reconciler.cleanupCaptureIdentities(t.Context(), capture))
	for _, object := range []*corev1.Secret{secret, reporterSecret} {
		err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(object), &corev1.Secret{})
		require.NoError(t, client.IgnoreNotFound(err))
		require.Equal(t, revoked, apierrors.IsNotFound(err), object.Name)
	}
}

func TestCleanupCaptureIdentitiesKeepsRegistryAccessForActiveCapture(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "capture",
			Namespace: "team",
			UID:       types.UID("capture-uid"),
			Labels:    map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
		},
		Status: v1alpha1.KernelCacheCaptureStatus{
			Phase:         v1alpha1.KernelCacheCapturePhaseCapturing,
			ActiveSession: &v1alpha1.KernelCacheCaptureSession{PodName: "capture-pod"},
		},
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: "capture-pod", Namespace: "team", UID: types.UID("pod-uid"),
		Annotations: map[string]string{registryauth.AccessSecretAnnotation: "mcv-registry-capture"},
	}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: "mcv-registry-capture", Namespace: "team", UID: types.UID("secret-uid"),
		Labels: map[string]string{registryauth.ManagedLabel: "true"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(
			pod, corev1.SchemeGroupVersion.WithKind("Pod"),
		)},
	}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(capture, pod, secret).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient, Reader: k8sClient}

	require.NoError(t, reconciler.cleanupCaptureIdentities(t.Context(), capture))
	remaining := &corev1.Secret{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(secret), remaining))
}

func TestArtifactSecurityConfigUsesControllerNamespace(t *testing.T) {
	config := &kernelcacheconfig.KernelCacheConfig{
		ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{
			Mode: string(kernelcachetypes.ModeCert),
			Cert: kernelcacheconfig.KernelCacheArtifactCertConfig{
				SigningProfileRef: "kernelcache-signer",
			},
		},
	}

	securityConfig := artifactSecurityConfig(config)
	require.Equal(t, constants.SystemNamespace+"/kernelcache-signer", securityConfig.Cert.SigningSecret)
}

// A label cannot hold the name of every Deployment, so the Pod says in an annotation which one a
// hashed label means.
func TestCapturePodOfADeploymentWithALongName(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	long := strings.Repeat("a", 60) + "." + strings.Repeat("b", 192)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "team"}}
	workload.Record(pod, long)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	reconciler := &KernelCacheCaptureReconciler{Client: k8sClient}

	require.True(t, capturePodPredicate().Create(event.CreateEvent{Object: pod}))
	require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: "team", Name: long}}},
		reconciler.capturePodSourceRequests(t.Context(), pod))

	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: long,
		}},
	}
	result := map[string]string{runtimeResultSourcePodNameKey: pod.Name}
	found, err := reconciler.capturePod(t.Context(), capture, result)
	require.NoError(t, err)
	require.Equal(t, pod.Name, found.Name)

	capture.Spec.SourceRef.Name = long[:252] + "c"
	_, err = reconciler.capturePod(t.Context(), capture, result)
	require.ErrorContains(t, err, "does not belong to sourceRef")
}
