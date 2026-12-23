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
package kernelcachenode

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcachelabels "github.com/talt5/localmodelcache/pkg/kernelcache/labels"
)

// A pull that fails changes only the prefetch Pod: its Job says nothing until its deadline. The webhook
// leaves the cache out for the Pods of the node only once the status says Error.
func TestAgentSeesAPullThatFails(t *testing.T) {
	const nodeName = "gpu-node-1"
	const pulling, failed, ready = v1alpha1.KernelCacheNodePreparationStatePulling, v1alpha1.KernelCacheNodePreparationStateError, v1alpha1.KernelCacheNodePreparationStateReady
	for name, test := range map[string]struct {
		reason string
		job    batchv1.JobStatus
		state  v1alpha1.KernelCacheNodePreparationState
		again  time.Duration
	}{
		"the Pod is new":                  {state: pulling, again: prefetchCheckInterval},
		"the node pulls":                  {reason: "ContainerCreating", state: pulling, again: prefetchCheckInterval},
		"another container comes first":   {reason: "PodInitializing", state: pulling, again: prefetchCheckInterval},
		"containerd cannot pull":          {reason: "ErrImagePull", state: failed, again: defaultReconcileInterval},
		"CRI-O cannot reach the registry": {reason: "RegistryUnavailable", state: failed, again: defaultReconcileInterval},
		"CRI-O does not trust the image":  {reason: "SignatureValidationFailed", state: failed, again: defaultReconcileInterval},
		"the kubelet waits to try again":  {reason: "ImagePullBackOff", state: failed, again: defaultReconcileInterval},
		"the pull worked after all": {reason: "ImagePullBackOff", state: ready, again: defaultReconcileInterval, job: batchv1.JobStatus{
			Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme} {
				require.NoError(t, add(scheme))
			}
			kernelCache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team"},
				Spec: v1alpha1.KernelCacheSpec{
					NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu-workers"},
					Artifact:     v1alpha1.KernelCacheArtifact{ImageReference: "registry.example.com/model@sha256:1", CPUModel: testCPU},
				},
			}
			kernelCacheNode := &v1alpha1.KernelCacheNode{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName},
				Status: v1alpha1.KernelCacheNodeStatus{CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{"team/model": {
					KernelCacheRef: v1alpha1.NamespacedName{Namespace: "team", Name: "model"},
					ImageReference: kernelCache.Spec.Artifact.ImageReference,
					State:          pulling,
				}}},
			}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "prefetch-model-1", Namespace: "jobs", Labels: map[string]string{batchv1.JobNameLabel: "prefetch-model"}},
				Spec:       corev1.PodSpec{NodeName: nodeName},
				Status:     corev1.PodStatus{Phase: corev1.PodPending},
			}
			if test.reason != "" {
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
					Reason: test.reason, Message: "what the kubelet says",
				}}}}
			}
			test.job.StartTime = &metav1.Time{Time: time.Now()}
			test.job.Active = 1
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(kernelCacheNode).WithObjects(
				kernelCache, kernelCacheNode, pod,
				&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"role": "gpu"}}, Status: corev1.NodeStatus{
					Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
				}},
				&v1alpha1.KernelCacheNodeGroup{
					ObjectMeta: metav1.ObjectMeta{Name: "gpu-workers"},
					Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
					Data:       map[string]string{"kernelcache": `{"enabled":true,"jobNamespace":"jobs"}`},
				},
				&batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: "prefetch-model", Namespace: "jobs", Labels: map[string]string{
						kernelCacheNameLabel:      kernelcachelabels.Value("model"),
						kernelCacheNamespaceLabel: kernelcachelabels.Value("team"),
						kernelCacheNodeLabel:      kernelcachelabels.Value(nodeName),
					}},
					Status: test.job,
				},
			).Build()
			reconciler := &KernelCacheNodeReconciler{Client: k8sClient, NodeName: nodeName}

			result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: nodeName}})
			require.NoError(t, err)
			require.Equal(t, test.again, result.RequeueAfter)
			current := &v1alpha1.KernelCacheNode{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: nodeName}, current))
			require.Equal(t, test.state, current.Status.CacheStatus["team/model"].State)
			if test.state == failed {
				require.Equal(t, "what the kubelet says", current.Status.CacheStatus["team/model"].Message)
			}
		})
	}
}
