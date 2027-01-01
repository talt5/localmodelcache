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
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

var _ = Describe("The disk of the models", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 100
	)
	held := v1alpha1.LocalModelInfo{ModelName: "held", SourceModelUri: "hf://org/held-on-disk", NodeGroup: "gpu"}
	missing := v1alpha1.LocalModelInfo{ModelName: "missing", SourceModelUri: "hf://org/not-on-disk", NodeGroup: "gpu"}

	var worker string
	var configMap *corev1.ConfigMap
	BeforeEach(func(ctx SpecContext) {
		fsMock.clear()
		diskMounted.Store(false)
		worker = fmt.Sprintf("disk-%d", time.Now().UnixNano())
		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data: map[string]string{
				"localModel":         `{"jobNamespace": "localmodelcache-jobs", "reconcilationFrequencyInSecs": 1, "requireMountedHostPath": true}`,
				"storageInitializer": `{"image": "initializer", "cpuRequest": "1", "cpuLimit": "1", "memoryRequest": "1Gi", "memoryLimit": "1Gi"}`,
			},
		}
		Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, configMap)).To(Succeed()) })
		nodeName = worker
	})
	hold := func(ctx SpecContext, models ...v1alpha1.LocalModelInfo) {
		GinkgoHelper()
		localModelNode := &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: append([]v1alpha1.LocalModelInfo{}, models...)},
		}
		Expect(k8sClient.Create(ctx, localModelNode)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, localModelNode)).To(Succeed()) })
	}
	status := func(ctx SpecContext) func() v1alpha1.LocalModelNodeStatus {
		return func() v1alpha1.LocalModelNodeStatus {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return v1alpha1.LocalModelNodeStatus{}
			}
			return localModelNode.Status
		}
	}
	disk := func(ctx SpecContext) func() metav1.ConditionStatus {
		return func() metav1.ConditionStatus {
			condition := meta.FindStatusCondition(status(ctx)().Conditions, "ModelDiskMounted")
			return ptr.Deref(condition, metav1.Condition{}).Status
		}
	}
	nodeJobs := func(ctx SpecContext) func() ([]batchv1.Job, error) {
		return func() ([]batchv1.Job, error) {
			list := &batchv1.JobList{}
			err := k8sClient.List(ctx, list, client.InNamespace("localmodelcache-jobs"), client.MatchingLabels{"node": worker})
			return list.Items, err
		}
	}
	addFolder := func(model v1alpha1.LocalModelInfo) {
		fsMock.mockModel(&MockFileInfo{name: model.StorageKey(), isDir: true})
	}

	It("Should download nothing until it is mounted, and go on where it was", func(ctx SpecContext) {
		// A node that has one of two models. It reboots without its disk, where neither is.
		diskMounted.Store(true)
		addFolder(held)
		hold(ctx, held, missing)
		Eventually(nodeJobs(ctx), timeout, interval).Should(HaveLen(1))
		Eventually(disk(ctx), timeout, interval).Should(Equal(metav1.ConditionTrue))
		Expect(status(ctx)().ModelStatus).To(HaveKeyWithValue("held", v1alpha1.ModelDownloaded))

		diskMounted.Store(false)
		Eventually(disk(ctx), timeout, interval).Should(Equal(metav1.ConditionFalse))
		fsMock.clear()
		Eventually(nodeJobs(ctx), timeout, interval).Should(BeEmpty(), "the Job would start a Pod again")
		Consistently(nodeJobs(ctx), 3*time.Second, interval).Should(BeEmpty())
		Expect(fsMock.isStaged(missing.StorageKey())).To(BeFalse(), "nothing is written to the node's own disk")
		Expect(status(ctx)().ModelStatus).To(HaveKeyWithValue("held", v1alpha1.ModelDownloaded), "it is on the missing disk")
		Expect(status(ctx)().UsageObservedTime).To(BeNil(), "the controller evicts nothing meanwhile")

		addFolder(held)
		diskMounted.Store(true)
		Eventually(disk(ctx), timeout, interval).Should(Equal(metav1.ConditionTrue))
		Eventually(nodeJobs(ctx), timeout, interval).Should(HaveLen(1))
		jobs, err := nodeJobs(ctx)()
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs[0].Labels).To(HaveKeyWithValue("model", "missing"), "the model that the disk holds is not downloaded again")
		Expect(status(ctx)().UsageObservedTime).NotTo(BeNil())
	})

	It("Should make each download Pod look for it before it writes", func(ctx SpecContext) {
		diskMounted.Store(true)
		hold(ctx, missing)
		Eventually(nodeJobs(ctx), timeout, interval).Should(HaveLen(1))
		jobs, err := nodeJobs(ctx)()
		Expect(err).NotTo(HaveOccurred())
		spec := jobs[0].Spec.Template.Spec
		Expect(spec.InitContainers).To(HaveLen(1))
		check := spec.InitContainers[0]
		Expect(check.Image).To(Equal("node-agent"), "the image of the agent is on the node")
		download := spec.Containers[0].VolumeMounts[0]
		Expect(check.Args).To(Equal([]string{"check-model-disk", "/var/mnt/models", download.SubPath}))
		download.ReadOnly = true
		Expect(check.VolumeMounts).To(Equal([]corev1.VolumeMount{download}), "the folder that the download writes to")
		Expect(jobs[0].Spec.PodFailurePolicy.Rules).To(ConsistOf(SatisfyAll(
			HaveField("Action", batchv1.PodFailurePolicyActionFailJob),
			HaveField("OnExitCodes.ContainerName", HaveValue(Equal(check.Name))),
			HaveField("OnExitCodes.Values", ConsistOf(int32(notMountedExitCode))),
		)))
	})

	It("Should keep the models that it finds on the disk of a new LocalModelNode", func(ctx SpecContext) {
		hold(ctx)
		Eventually(disk(ctx), timeout, interval).Should(Equal(metav1.ConditionFalse))
		Expect(status(ctx)().FoundModels).To(BeEmpty())

		addFolder(held)
		diskMounted.Store(true)
		Eventually(func() []v1alpha1.FoundModel { return status(ctx)().FoundModels }, timeout, interval).Should(
			ConsistOf(HaveField("StorageKey", held.StorageKey())), "the controller decides about them")
		Consistently(func() (bool, error) { return fsMock.hasModelFolder(held.StorageKey()) }, 2*time.Second, interval).Should(BeTrue())
	})

	It("Should not look for it unless the settings ask for it", func(ctx SpecContext) {
		configMap.Data["localModel"] = `{"jobNamespace": "localmodelcache-jobs", "reconcilationFrequencyInSecs": 1}`
		Expect(k8sClient.Update(ctx, configMap)).To(Succeed())
		hold(ctx, missing)
		Eventually(nodeJobs(ctx), timeout, interval).Should(HaveLen(1))
		jobs, err := nodeJobs(ctx)()
		Expect(err).NotTo(HaveOccurred())
		Expect(jobs[0].Spec.Template.Spec.InitContainers).To(BeEmpty())
		Expect(jobs[0].Spec.PodFailurePolicy).To(BeNil())
		Consistently(disk(ctx), 2*time.Second, interval).Should(BeEmpty())
	})
})
