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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

// No watch tells the controller when somebody creates the job namespace, raises the quota that
// refused its Jobs or removes what has their ServiceAccount's name, nor when the API server answers
// again. A KernelCache that could not be prepared for such a reason is tried again.
func TestKernelCacheRetriesWhatNoWatchReports(t *testing.T) {
	jobs := func() client.Object {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}}
	}
	reserved := func() client.Object {
		return &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: kernelCachePrefetchServiceAccount, Namespace: "jobs"}}
	}
	for name, test := range map[string]struct {
		objects []client.Object
		// failCreate and failList are what the API server fails until the cause is gone.
		failCreate, failList bool
		resolve              func(context.Context, client.Client) error
	}{
		"the job namespace is missing": {resolve: func(ctx context.Context, c client.Client) error { return c.Create(ctx, jobs()) }},
		"a quota refuses the Jobs":     {objects: []client.Object{jobs()}, failCreate: true},
		"the ServiceAccount of the Jobs is somebody else's": {
			objects: []client.Object{jobs(), reserved()},
			resolve: func(ctx context.Context, c client.Client) error { return c.Delete(ctx, reserved()) },
		},
		"the status of the nodes cannot be read": {objects: []client.Object{jobs()}, failList: true},
	} {
		t.Run(name, func(t *testing.T) {
			cache, objects := preparedCacheObjects()
			failing := true
			k8sClient := fake.NewClientBuilder().WithScheme(preparationScheme(t)).WithStatusSubresource(cache).WithObjects(append(objects, test.objects...)...).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*batchv1.Job); ok && failing && test.failCreate {
							return errors.New("exceeded quota")
						}
						return c.Create(ctx, obj, opts...)
					},
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if _, ok := list.(*v1alpha1.KernelCacheNodeList); ok && failing && test.failList {
							return errors.New("the API server does not answer")
						}
						return c.List(ctx, list, opts...)
					},
				}).Build()
			reconciler := &KernelCacheReconciler{Client: k8sClient}
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)}

			result, err := reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			current := &v1alpha1.KernelCache{}
			require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, current))
			require.Equal(t, reasonStorageError, meta.FindStatusCondition(current.Status.Conditions, kernelCacheReadyConditionType).Reason)
			require.Equal(t, time.Minute, result.RequeueAfter, "nothing else brings the KernelCache back")

			failing = false
			if test.resolve != nil {
				require.NoError(t, test.resolve(t.Context(), k8sClient))
			}
			_, err = reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, current))
			require.Equal(t, v1alpha1.KernelCacheStatePreparing, current.Status.State)
		})
	}
}

// A prefetch Job that cannot end, such as when the registry refuses the image, ends at its deadline.
// The controller then replaces it, as its node still needs the image.
func TestFailedArtifactPrefetchJobIsReplaced(t *testing.T) {
	cache, objects := preparedCacheObjects()
	k8sClient := fake.NewClientBuilder().WithScheme(preparationScheme(t)).WithStatusSubresource(cache).
		WithObjects(append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}})...).Build()
	reconciler := &KernelCacheReconciler{Client: k8sClient}
	reconcileCache := func() reconcile.Result {
		t.Helper()
		result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
		require.NoError(t, err)
		return result
	}
	jobs := func() []batchv1.Job {
		t.Helper()
		list := &batchv1.JobList{}
		require.NoError(t, k8sClient.List(t.Context(), list, client.InNamespace("jobs")))
		return list.Items
	}

	require.Zero(t, reconcileCache())
	require.Len(t, jobs(), 1)
	job := jobs()[0]
	require.Zero(t, reconcileCache())
	require.Len(t, jobs(), 1, "a Job that runs is left alone")

	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonDeadlineExceeded}}
	require.NoError(t, k8sClient.Status().Update(t.Context(), &job))
	require.Equal(t, prefetchJobRequeueDelay, reconcileCache().RequeueAfter, "the Job has to be gone before another takes its name")
	require.Empty(t, jobs())
	require.Zero(t, reconcileCache())
	require.Len(t, jobs(), 1)
	require.Empty(t, jobs()[0].Status.Conditions)
}

func preparationScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, rbacv1.AddToScheme, v1alpha1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	return scheme
}

// preparedCacheObjects returns a KernelCache, and it with what the controller needs to prefetch it on
// one node, except the job namespace.
func preparedCacheObjects() (*v1alpha1.KernelCache, []client.Object) {
	cache := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{
			Artifact:     v1alpha1.KernelCacheArtifact{ImageReference: "registry.example/cache@sha256:" + strings.Repeat("a", 64), CPUModel: testCPU},
			NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
		},
	}
	return cache, []client.Object{
		cache,
		&v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}}},
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"role": "gpu"}},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
		&v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}, Status: v1alpha1.KernelCacheNodeStatus{
			CPUModels:   []string{testCPU},
			CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{"team/cache": {State: v1alpha1.KernelCacheNodePreparationStatePending}},
		}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data:       map[string]string{"kernelcache": `{"enabled":true,"jobNamespace":"jobs","artifactSecurity":{"mode":"none"}}`},
		},
	}
}
