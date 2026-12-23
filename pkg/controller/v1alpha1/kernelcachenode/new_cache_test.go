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

// The kubelet lists an image some time after it pulled it. A cache whose prefetch Job just ended is
// ready although the node does not list its image yet, and another cache that comes in that time
// changes nothing about it: a Pod created then would start without it.
func TestReadyCacheStaysReadyWhileTheNodeListsItsImages(t *testing.T) {
	const nodeName = "gpu-node-1"
	image := func(name string) string { return "registry.example.com/" + name + "@sha256:" + name }
	cache := func(name string) *v1alpha1.KernelCache {
		return &v1alpha1.KernelCache{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"},
			Spec: v1alpha1.KernelCacheSpec{
				NodeGroupRef: &corev1.LocalObjectReference{Name: "gpu-workers"},
				Artifact:     v1alpha1.KernelCacheArtifact{ImageReference: image(name), CPUModel: testCPU},
			},
		}
	}
	// jobEndedAgo is how long ago the prefetch Job of the ready cache completed. Zero is a Job that is gone.
	for name, test := range map[string]struct {
		jobEndedAgo time.Duration
		// checked is the state after the check of all images, at the start of the agent and each hour.
		checked v1alpha1.KernelCacheNodePreparationState
	}{
		"its Job just ended": {jobEndedAgo: 20 * time.Second, checked: v1alpha1.KernelCacheNodePreparationStateReady},
		"its Job ended long ago, and somebody removed the image": {jobEndedAgo: 10 * time.Minute, checked: v1alpha1.KernelCacheNodePreparationStatePending},
		"its Job is gone, and somebody removed the image":        {checked: v1alpha1.KernelCacheNodePreparationStatePending},
	} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme} {
				require.NoError(t, add(scheme))
			}
			ready := cache("ready")
			kernelCacheNode := &v1alpha1.KernelCacheNode{
				ObjectMeta: metav1.ObjectMeta{Name: nodeName},
				Status: v1alpha1.KernelCacheNodeStatus{CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{"team/ready": {
					KernelCacheRef: v1alpha1.NamespacedName{Namespace: "team", Name: "ready"},
					ImageReference: ready.Spec.Artifact.ImageReference,
					State:          v1alpha1.KernelCacheNodePreparationStateReady,
				}}},
			}
			objects := []client.Object{
				ready, cache("new"), kernelCacheNode,
				&corev1.Node{
					ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"role": "gpu"}},
					Status: corev1.NodeStatus{
						Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
						Images:     []corev1.ContainerImage{{Names: []string{"registry.example.com/vllm:v1"}}},
					},
				},
				&v1alpha1.KernelCacheNodeGroup{
					ObjectMeta: metav1.ObjectMeta{Name: "gpu-workers"},
					Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
				},
				&corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
					Data:       map[string]string{"kernelcache": `{"enabled":true,"jobNamespace":"jobs"}`},
				},
			}
			if test.jobEndedAgo > 0 {
				ended := metav1.NewTime(time.Now().Add(-test.jobEndedAgo))
				objects = append(objects, &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{Name: "prefetch-ready", Namespace: "jobs", Labels: map[string]string{
						kernelCacheNameLabel:      kernelcachelabels.Value("ready"),
						kernelCacheNamespaceLabel: kernelcachelabels.Value("team"),
						kernelCacheNodeLabel:      kernelcachelabels.Value(nodeName),
					}},
					Status: batchv1.JobStatus{CompletionTime: &ended, Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}},
				})
			}
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(kernelCacheNode).WithObjects(objects...).Build()
			reconciler := &KernelCacheNodeReconciler{Client: k8sClient, NodeName: nodeName}
			states := func() map[string]v1alpha1.KernelCacheNodePreparationState {
				current := &v1alpha1.KernelCacheNode{}
				require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: nodeName}, current))
				found := map[string]v1alpha1.KernelCacheNodePreparationState{}
				for key, info := range current.Status.CacheStatus {
					found[key] = info.State
				}
				return found
			}

			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: nodeName}})
			require.NoError(t, err)
			require.Equal(t, map[string]v1alpha1.KernelCacheNodePreparationState{
				"team/ready": v1alpha1.KernelCacheNodePreparationStateReady,
				"team/new":   v1alpha1.KernelCacheNodePreparationStatePending,
			}, states(), "a new cache says nothing about the ready one")

			require.NoError(t, reconciler.validateNodeImages(t.Context()))
			require.Equal(t, test.checked, states()["team/ready"])
		})
	}
}
