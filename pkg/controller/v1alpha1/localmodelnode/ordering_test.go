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

package localmodelnode

import (
	"context"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

var _ = Describe("The order of deletions and downloads", func() {
	const (
		timeout    = time.Second * 10
		interval   = time.Millisecond * 100
		worker     = "worker-ordering"
		model      = "added"
		evictedURI = "s3://bucket/evicted"
	)
	evicted := v1alpha1.GetStorageKey(evictedURI, nil)

	// A node group that evicts a model for another gives both changes to the node at once. The
	// folder must go before the new download fills the disk.
	It("Should delete unknown model folders before it starts a download", func(ctx SpecContext) {
		fsMock.clear()
		fsMock.mockModel(&MockFileInfo{name: evicted, isDir: true})
		var jobsWhenRemoved atomic.Int32
		jobsWhenRemoved.Store(-1)
		fsMock.onRemove = func(name string) {
			if name != evicted {
				return
			}
			jobs := &batchv1.JobList{}
			if err := k8sClient.List(context.Background(), jobs, client.InNamespace("localmodelcache-jobs"),
				client.MatchingLabels{modelLabel: model, nodeLabel: worker}); err == nil {
				jobsWhenRemoved.Store(int32(len(jobs.Items)))
			}
		}
		DeferCleanup(func() { fsMock.onRemove = nil })
		nodeName = worker

		objects := []client.Object{
			&corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
				Data: map[string]string{
					"localModel":         `{"jobNamespace": "localmodelcache-jobs"}`,
					"storageInitializer": `{"image": "storage-initializer", "cpuRequest": "100m", "cpuLimit": "1", "memoryRequest": "200Mi", "memoryLimit": "1Gi"}`,
				},
			},
			&v1alpha1.ClusterStorageContainer{
				ObjectMeta: metav1.ObjectMeta{Name: "ordering"},
				Spec: v1alpha1.StorageContainerSpec{
					SupportedUriFormats: []v1alpha1.SupportedUriFormat{{Prefix: "s3://"}},
					Container:           corev1.Container{Name: "name", Image: "image"},
				},
			},
			&v1alpha1.LocalModelNodeGroup{
				ObjectMeta: metav1.ObjectMeta{Name: "ordering"},
				Spec: v1alpha1.LocalModelNodeGroupSpec{
					PersistentVolumeSpec: corev1.PersistentVolumeSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						Capacity:    corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
						PersistentVolumeSource: corev1.PersistentVolumeSource{
							HostPath: &corev1.HostPathVolumeSource{Path: "/models", Type: ptr.To(corev1.HostPathDirectory)},
						},
					},
				},
			},
			&corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: worker},
				Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
			},
		}
		for _, obj := range objects {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
		}
		// The node holds the model that is evicted.
		localModelNode := &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
				{SourceModelUri: evictedURI, ModelName: "evicted", NodeGroup: "ordering"},
			}},
		}
		Expect(k8sClient.Create(ctx, localModelNode)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, localModelNode))).To(Succeed())
		})
		Eventually(func() v1alpha1.ModelStatus {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
				return ""
			}
			return localModelNode.Status.ModelStatus["evicted"]
		}, timeout, interval).Should(Equal(v1alpha1.ModelDownloaded))

		// The node group evicts it for another model in one change.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
				return err
			}
			localModelNode.Spec.LocalModels = []v1alpha1.LocalModelInfo{{SourceModelUri: "s3://bucket/added", ModelName: model, NodeGroup: "ordering"}}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())

		Eventually(jobsWhenRemoved.Load, timeout, interval).Should(BeNumerically(">=", 0), "the unknown folder should be removed")
		Expect(jobsWhenRemoved.Load()).To(BeZero(), "the folder must be removed before the download Job is created")
		Eventually(func() int {
			jobs := &batchv1.JobList{}
			_ = k8sClient.List(ctx, jobs, client.InNamespace("localmodelcache-jobs"), client.MatchingLabels{modelLabel: model, nodeLabel: worker})
			return len(jobs.Items)
		}, timeout, interval).Should(Equal(1), "then the download starts")
	})
})
