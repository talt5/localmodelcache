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

// No watch tells the controller when somebody creates the job namespace or raises the quota that
// refused its Jobs. A KernelCache that could not be prepared for such a reason is tried again.
func TestKernelCacheRetriesWhatNoWatchReports(t *testing.T) {
	for name, test := range map[string]struct {
		jobNamespace bool
		createJob    error
	}{
		"the job namespace is missing": {},
		"a quota refuses the Jobs":     {jobNamespace: true, createJob: errors.New("exceeded quota")},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, batchv1.AddToScheme, rbacv1.AddToScheme, v1alpha1.AddToScheme} {
				require.NoError(t, add(scheme))
			}
			cache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
				Spec: v1alpha1.KernelCacheSpec{
					Artifact:     v1alpha1.KernelCacheArtifact{ImageReference: "registry.example/cache@sha256:" + strings.Repeat("a", 64), CPUModel: testCPU},
					NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
				},
			}
			objects := []client.Object{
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
			if test.jobNamespace {
				objects = append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}})
			}
			refuse := test.createJob
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cache).WithObjects(objects...).
				WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if _, ok := obj.(*batchv1.Job); ok && refuse != nil {
						return refuse
					}
					return c.Create(ctx, obj, opts...)
				}}).Build()
			reconciler := &KernelCacheReconciler{Client: k8sClient}
			request := reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)}

			result, err := reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			current := &v1alpha1.KernelCache{}
			require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, current))
			require.Equal(t, reasonStorageError, meta.FindStatusCondition(current.Status.Conditions, kernelCacheReadyConditionType).Reason)
			require.Equal(t, time.Minute, result.RequeueAfter, "nothing else brings the KernelCache back")

			if !test.jobNamespace {
				require.NoError(t, k8sClient.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}}))
			}
			refuse = nil
			_, err = reconciler.Reconcile(t.Context(), request)
			require.NoError(t, err)
			require.NoError(t, k8sClient.Get(t.Context(), request.NamespacedName, current))
			require.Equal(t, v1alpha1.KernelCacheStatePreparing, current.Status.State)
		})
	}
}
