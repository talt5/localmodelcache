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
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

func TestKernelCacheReconcilerCreatesPrefetchJobAndAggregatesStatus(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := rbacv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	cache := &v1alpha1.KernelCache{
		ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
		Spec: v1alpha1.KernelCacheSpec{
			Artifact: v1alpha1.KernelCacheArtifact{
				ImageReference: "registry.example/cache@sha256:" + strings.Repeat("a", 64),
				CPUModel:       testCPU,
				Identity: v1alpha1.KernelCacheIdentity{Factors: map[string]string{
					"runtimeImage": "registry.example/vllm@sha256:" + strings.Repeat("b", 64),
				}},
			},
			NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
		},
	}
	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: map[string]string{"role": "gpu", "kubernetes.io/hostname": "node-a"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	kernelCacheNode := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: node.Name}, Status: v1alpha1.KernelCacheNodeStatus{CPUModels: []string{testCPU}, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{
		"team/cache": {State: v1alpha1.KernelCacheNodePreparationStatePending},
	}}}
	configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, Data: map[string]string{
		"kernelcache": `{"enabled":true,"jobNamespace":"jobs","prefetchImage":"example/prefetch:latest","runtimeImagePrefetch":{"enabled":true},"artifactSecurity":{"mode":"none"}}`,
	}}
	jobNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cache).WithObjects(cache, group, node, kernelCacheNode, configMap, jobNamespace).Build()
	reconciler := &KernelCacheReconciler{Client: k8sClient}

	if _, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)}); err != nil {
		t.Fatal(err)
	}

	updated := &v1alpha1.KernelCache{}
	if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), updated); err != nil {
		t.Fatal(err)
	}
	if updated.Status.State != v1alpha1.KernelCacheStatePreparing ||
		updated.Status.Counts == nil ||
		updated.Status.Counts.NodeCount != 1 ||
		updated.Status.Counts.NodesPreparing != 1 {
		t.Fatalf("unexpected KernelCache status: %#v", updated.Status)
	}

	serviceAccount := &corev1.ServiceAccount{}
	if err := k8sClient.Get(t.Context(), client.ObjectKey{Name: kernelCachePrefetchServiceAccount, Namespace: "jobs"}, serviceAccount); err != nil {
		t.Fatalf("expected prefetch ServiceAccount: %v", err)
	}
	jobs := &batchv1.JobList{}
	if err := k8sClient.List(t.Context(), jobs, client.InNamespace("jobs")); err != nil {
		t.Fatal(err)
	}
	if len(jobs.Items) != 2 {
		t.Fatalf("expected OCI and runtime image prefetch Jobs, got %d", len(jobs.Items))
	}
	runtimeJobs := 0
	for i := range jobs.Items {
		if jobs.Items[i].Spec.Template.Spec.ServiceAccountName != kernelCachePrefetchServiceAccount {
			t.Fatalf("unexpected Job ServiceAccountName: %q", jobs.Items[i].Spec.Template.Spec.ServiceAccountName)
		}
		deadline := kernelCachePrefetchActiveDeadlineSeconds
		if jobs.Items[i].Labels[runtimeImagePrefetchJobLabel] == "true" {
			runtimeJobs++
			deadline = runtimeImagePrefetchActiveDeadlineSeconds
		}
		require.Equal(t, &deadline, jobs.Items[i].Spec.ActiveDeadlineSeconds, jobs.Items[i].Name)
	}
	if runtimeJobs != 1 {
		t.Fatalf("expected one runtime image prefetch Job, got %d", runtimeJobs)
	}
}

func TestKernelCacheReconcilerAggregatesStatusDespiteRuntimePrefetchFailure(t *testing.T) {
	for _, ready := range []bool{true, false} {
		for _, operation := range []string{"deleting", "get", "create", "delete"} {
			stateName := "Preparing"
			if ready {
				stateName = "Ready"
			}
			t.Run(stateName+"/"+operation, func(t *testing.T) {
				scheme := runtime.NewScheme()
				if err := v1alpha1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				if err := corev1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				if err := rbacv1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}
				if err := batchv1.AddToScheme(scheme); err != nil {
					t.Fatal(err)
				}

				runtimeImage := "registry.example/vllm@sha256:" + strings.Repeat("b", 64)
				cache := &v1alpha1.KernelCache{
					ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
					Spec: v1alpha1.KernelCacheSpec{
						Artifact: v1alpha1.KernelCacheArtifact{
							ImageReference: "registry.example/cache@sha256:" + strings.Repeat("a", 64),
							CPUModel:       testCPU,
							Identity:       v1alpha1.KernelCacheIdentity{Factors: map[string]string{"runtimeImage": runtimeImage}},
						},
						NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu"},
					},
				}
				group := &v1alpha1.KernelCacheNodeGroup{
					ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
					Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
				}
				node := &corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: "node-uid", Labels: map[string]string{"role": "gpu", "kubernetes.io/hostname": "node-a"}},
					Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
				}
				kernelCacheNode := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: node.Name}, Status: v1alpha1.KernelCacheNodeStatus{CPUModels: []string{testCPU}, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{
					"team/cache": {State: v1alpha1.KernelCacheNodePreparationStateReady},
				}}}
				if !ready {
					kernelCacheNode.Status.CacheStatus["team/cache"] = v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStatePending}
				}
				configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace}, Data: map[string]string{
					"kernelcache": `{"enabled":true,"jobNamespace":"jobs","prefetchImage":"example/prefetch:latest","runtimeImagePrefetch":{"enabled":true},"artifactSecurity":{"mode":"none"}}`,
				}}
				jobNamespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "jobs"}}
				deletionTime := metav1.Now()
				deletingJob := buildImagePrefetchJob(imagePrefetchJobOptions{
					name: runtimeImagePrefetchJobName(runtimeImage, node, nil), namespace: "jobs",
					containerName: "runtime-image-prefetch", helperImage: "example/prefetch:latest",
					imageReference: runtimeImage, volumeName: runtimeImagePrefetchVolumeName,
					mountPath: runtimeImagePrefetchMountPath, node: node,
				})
				deletingJob.DeletionTimestamp = &deletionTime
				deletingJob.Finalizers = []string{"test.local.cache.ai/prefetch-job"}
				apiErr := errors.New("runtime prefetch API unavailable")
				runtimeJobName := deletingJob.Name
				builder := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(cache).WithObjects(cache, group, node, kernelCacheNode, configMap, jobNamespace)
				if operation == "deleting" {
					builder.WithObjects(deletingJob)
				}
				if operation == "delete" {
					deletingJob.DeletionTimestamp = nil
					deletingJob.Finalizers = nil
					deletingJob.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}
					builder.WithObjects(deletingJob)
				}
				k8sClient := builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
						if _, ok := obj.(*batchv1.Job); ok && key.Name == runtimeJobName && operation == "get" {
							return apiErr
						}
						return c.Get(ctx, key, obj, opts...)
					},
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						if _, ok := obj.(*batchv1.Job); ok && obj.GetName() == runtimeJobName && operation == "create" {
							return apiErr
						}
						return c.Create(ctx, obj, opts...)
					},
					Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						if _, ok := obj.(*batchv1.Job); ok && obj.GetName() == runtimeJobName && operation == "delete" {
							return apiErr
						}
						return c.Delete(ctx, obj, opts...)
					},
				}).Build()
				reconciler := &KernelCacheReconciler{Client: k8sClient}

				result, err := reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cache)})
				if operation == "deleting" {
					if err != nil || result.RequeueAfter != prefetchJobRequeueDelay {
						t.Fatalf("expected deletion requeue without error, got %#v, %v", result, err)
					}
				} else if !errors.Is(err, apiErr) || result.RequeueAfter != 0 {
					t.Fatalf("expected API error for rate-limited retry, got %#v, %v", result, err)
				}
				updated := &v1alpha1.KernelCache{}
				if err := k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), updated); err != nil {
					t.Fatal(err)
				}
				if string(updated.Status.State) != stateName {
					t.Fatalf("expected artifact status %s, got %#v", stateName, updated.Status)
				}
				if updated.Status.Counts == nil || updated.Status.Counts.NodeCount != 1 ||
					(ready && updated.Status.Counts.NodesReady != 1) ||
					(!ready && updated.Status.Counts.NodesPreparing != 1) {
					t.Fatalf("unexpected artifact counts: %#v", updated.Status.Counts)
				}
			})
		}
	}
}

func TestAggregateKernelCacheNodeStatuses(t *testing.T) {
	const (
		ready     = v1alpha1.KernelCacheNodePreparationStateReady
		pulling   = v1alpha1.KernelCacheNodePreparationStatePulling
		failed    = v1alpha1.KernelCacheNodePreparationStateError
		notListed = v1alpha1.KernelCacheNodePreparationState("")
	)
	counts := func(ready, preparing, failed int) kernelCacheAggregate {
		return kernelCacheAggregate{NodesReady: ready, NodesPreparing: preparing, NodesError: failed}
	}
	for name, test := range map[string]struct {
		nodes   []v1alpha1.KernelCacheNodePreparationState
		counts  kernelCacheAggregate
		state   v1alpha1.KernelCacheState
		reason  string
		message string
	}{
		"ready on all nodes":   {nodes: []v1alpha1.KernelCacheNodePreparationState{ready, ready}, counts: counts(2, 0, 0), state: "Ready", reason: reasonCacheReady, message: "cache is ready on all selected nodes"},
		"one node still pulls": {nodes: []v1alpha1.KernelCacheNodePreparationState{ready, pulling}, counts: counts(1, 1, 0), state: "Preparing", reason: reasonPreparing, message: "cache preparation is in progress"},
		"a node says nothing":  {nodes: []v1alpha1.KernelCacheNodePreparationState{ready, notListed}, counts: counts(1, 1, 0), state: "Preparing", reason: reasonPreparing, message: "cache preparation is in progress"},
		"one node failed": {
			nodes: []v1alpha1.KernelCacheNodePreparationState{ready, failed, pulling}, counts: counts(1, 1, 1), state: "Degraded", reason: reasonPreparationFailed,
			message: "1 of 3 nodes cannot get the cache: n1. Pods that can land on none of them still load it. On n1: no space on n1",
		},
		"many nodes failed": {
			nodes: []v1alpha1.KernelCacheNodePreparationState{failed, failed, failed, failed, failed, ready, failed, failed}, counts: counts(1, 0, 7), state: "Degraded", reason: reasonPreparationFailed,
			message: "7 of 8 nodes cannot get the cache: n0, n1, n2, n3, n4 and 2 more. Pods that can land on none of them still load it. On n0: no space on n0",
		},
		"no node has it yet, and one failed": {
			nodes: []v1alpha1.KernelCacheNodePreparationState{pulling, failed}, counts: counts(0, 1, 1), state: "Error", reason: reasonPreparationFailed,
			message: "1 of 2 nodes cannot get the cache: n1. On n1: no space on n1",
		},
		"all nodes failed": {
			nodes: []v1alpha1.KernelCacheNodePreparationState{failed, failed}, counts: counts(0, 0, 2), state: "Error", reason: reasonPreparationFailed,
			message: "2 of 2 nodes cannot get the cache: n0, n1. On n0: no space on n0",
		},
	} {
		t.Run(name, func(t *testing.T) {
			names, nodes := []string{}, &v1alpha1.KernelCacheNodeList{}
			for index, state := range test.nodes {
				node := v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("n%d", index)}}
				if state != notListed {
					info := v1alpha1.KernelCacheNodeCacheInfo{State: state}
					if state == failed {
						info.Message = "no space on " + node.Name
					}
					node.Status.CacheStatus = map[string]v1alpha1.KernelCacheNodeCacheInfo{"team/cache": info}
				}
				names, nodes.Items = append(names, node.Name), append(nodes.Items, node)
			}
			want := test.counts
			want.NodeCount, want.State, want.Reason, want.Message = len(names), test.state, test.reason, test.message
			cache := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"}}
			require.Equal(t, want, aggregateKernelCacheNodeStatuses(cache, names, nodes))
			// The informer lists the nodes in any order, and a status that changes with it never settles.
			slices.Reverse(names)
			require.Equal(t, want, aggregateKernelCacheNodeStatuses(cache, names, nodes))
		})
	}
}

func TestKernelCacheNodeGroupNameUsesDefault(t *testing.T) {
	cache := &v1alpha1.KernelCache{}
	if got := kernelCacheNodeGroupName(cache, "default-group"); got != "default-group" {
		t.Fatalf("expected default group, got %q", got)
	}
	cache.Spec.NodeGroupRef = &corev1.LocalObjectReference{Name: "explicit-group"}
	if got := kernelCacheNodeGroupName(cache, "default-group"); got != "explicit-group" {
		t.Fatalf("expected explicit group, got %q", got)
	}
}
