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
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

var _ = Describe("Model usage on the node", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 100
		root     = "/var/mnt/models"
	)

	var worker, namespace string
	BeforeEach(func(ctx SpecContext) {
		fsMock.clear()
		suffix := time.Now().UnixNano()
		worker, namespace = fmt.Sprintf("usage-%d", suffix), fmt.Sprintf("team-%d", suffix)
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data: map[string]string{
				"localModel":         `{"jobNamespace": "localmodelcache-jobs", "reconcilationFrequencyInSecs": 1}`,
				"storageInitializer": `{"image": "initializer", "cpuRequest": "1", "cpuLimit": "1", "memoryRequest": "1Gi", "memoryLimit": "1Gi"}`,
			},
		}
		Expect(k8sClient.Create(ctx, configMap)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, configMap)).To(Succeed()) })
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})).To(Succeed())
		group := &v1alpha1.LocalModelNodeGroup{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec: v1alpha1.LocalModelNodeGroupSpec{
				StorageLimit: resource.MustParse("10Gi"),
				PersistentVolumeSpec: corev1.PersistentVolumeSpec{
					AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
					PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: root}},
				},
				PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
				},
			},
		}
		Expect(k8sClient.Create(ctx, group)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, group)).To(Succeed()) })
		nodeName = worker
	})

	hold := func(ctx SpecContext, uris ...string) {
		GinkgoHelper()
		localModelNode := &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: worker},
			Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{}},
		}
		for i, uri := range uris {
			localModelNode.Spec.LocalModels = append(localModelNode.Spec.LocalModels,
				v1alpha1.LocalModelInfo{ModelName: fmt.Sprintf("model-%d", i), SourceModelUri: uri, NodeGroup: worker})
		}
		Expect(k8sClient.Create(ctx, localModelNode)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, localModelNode)).To(Succeed()) })
	}
	// claimOf creates a claim bound to a volume of a node path, or one that is not bound without it.
	claimOf := func(ctx SpecContext, name, nodePath string) {
		GinkgoHelper()
		claim := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
				Resources:        corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")}},
				StorageClassName: ptr.To(""),
			},
		}
		if nodePath != "" {
			volume := &corev1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: namespace + "-" + name},
				Spec: corev1.PersistentVolumeSpec{
					AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadOnlyMany},
					Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("1Gi")},
					PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: nodePath}},
					ClaimRef:               &corev1.ObjectReference{Namespace: namespace, Name: name},
				},
			}
			Expect(k8sClient.Create(ctx, volume)).To(Succeed())
			DeferCleanup(func(ctx SpecContext) { Expect(k8sClient.Delete(ctx, volume)).To(Succeed()) })
			claim.Spec.VolumeName = volume.Name
		}
		Expect(k8sClient.Create(ctx, claim)).To(Succeed())
	}
	podOn := func(ctx SpecContext, node, name string, claims ...string) *corev1.Pod {
		GinkgoHelper()
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: corev1.PodSpec{
				NodeName:   node,
				Containers: []corev1.Container{{Name: "vllm", Image: "vllm"}},
			},
		}
		for _, claim := range claims {
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: claim, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true},
			}})
		}
		Expect(k8sClient.Create(ctx, pod)).To(Succeed())
		return pod
	}
	finishPod := func(ctx SpecContext, pod *corev1.Pod) {
		GinkgoHelper()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pod), pod); err != nil {
				return err
			}
			pod.Status.Phase = corev1.PodSucceeded
			return k8sClient.Status().Update(ctx, pod)
		})).To(Succeed())
	}
	usage := func(ctx SpecContext) func() []v1alpha1.ModelUsage {
		return func() []v1alpha1.ModelUsage {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil || localModelNode.Status.UsageObservedTime == nil {
				return nil
			}
			return localModelNode.Status.ModelUsage
		}
	}
	withoutTimes := func(usage []v1alpha1.ModelUsage) []v1alpha1.ModelUsage {
		out := make([]v1alpha1.ModelUsage, 0, len(usage))
		for _, use := range usage {
			use.LastUsedTime = nil
			out = append(out, use)
		}
		return out
	}
	observed := func(ctx SpecContext) func() bool {
		return func() bool {
			localModelNode := &v1alpha1.LocalModelNode{}
			return k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode) == nil && localModelNode.Status.UsageObservedTime != nil
		}
	}
	hasFolder := func(storageKey string) func() bool {
		return func() bool {
			found, _ := fsMock.hasModelFolder(storageKey)
			return found
		}
	}

	It("Should report the Pods on the node that use a model", func(ctx SpecContext) {
		const uri = "hf://org/used"
		key := v1alpha1.GetStorageKey(uri, nil)
		hold(ctx, uri)
		claimOf(ctx, "used-gpu", root+"/models/"+key)
		claimOf(ctx, "subfolder", root+"/models/"+key+"/snapshots/main")
		claimOf(ctx, "download", root)
		claimOf(ctx, "unbound", "")
		pod := podOn(ctx, worker, "vllm", "used-gpu", "subfolder", "download", "unbound", "missing")
		podOn(ctx, "another-node", "elsewhere", "used-gpu")

		Eventually(func() []v1alpha1.ModelUsage { return withoutTimes(usage(ctx)()) }, timeout, interval).
			Should(Equal([]v1alpha1.ModelUsage{{StorageKey: key, Pods: 1, PendingPods: 1, UseCount: 1}}),
				"one Pod uses the model through two claims; the download volume at the root, a claim that is not bound and one that is missing are not models")

		finishPod(ctx, pod)
		Eventually(usage(ctx), timeout, interval).Should(ContainElement(SatisfyAll(
			HaveField("StorageKey", key), HaveField("Pods", int32(0)), HaveField("UseCount", int64(1)), HaveField("LastUsedTime", Not(BeNil())),
		)), "the time the last Pod stopped is kept while the model is on the node")
	})

	// shortGrace makes the node agent delete the folders it found, and that nothing keeps, after two
	// seconds rather than ten minutes. The status stores whole seconds, so a found time read back
	// can be up to a second earlier than the pass that wrote it: with a grace of one second, the
	// next pass, a moment later, could already delete the folder.
	shortGrace := func() {
		previous := foundModelGracePeriod
		foundModelGracePeriod = 2 * time.Second
		DeferCleanup(func() { foundModelGracePeriod = previous })
	}
	found := func(ctx SpecContext) func() []string {
		return func() []string {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return []string{err.Error()}
			}
			keys := []string{}
			for _, model := range localModelNode.Status.FoundModels {
				keys = append(keys, model.StorageKey)
			}
			return keys
		}
	}

	It("Should keep the folder of a model that a Pod on the node uses until the Pod stops", func(ctx SpecContext) {
		shortGrace()
		key := v1alpha1.GetStorageKey("hf://org/evicted", nil)
		fsMock.mockModel(&MockFileInfo{name: key, isDir: true})
		claimOf(ctx, "evicted-gpu", root+"/models/"+key)
		pod := podOn(ctx, worker, "vllm", "evicted-gpu")
		hold(ctx)

		Eventually(usage(ctx), timeout, interval).Should(ContainElement(HaveField("StorageKey", key)),
			"a model that is off the spec is reported while a Pod uses it, so that the controller puts it back")
		Eventually(found(ctx), timeout, interval).Should(ConsistOf(key), "the controller counts the folder that stays")
		Consistently(hasFolder(key), 2*time.Second, interval).Should(BeTrue())

		finishPod(ctx, pod)
		Eventually(hasFolder(key), timeout, interval).Should(BeFalse())
		Eventually(usage(ctx), timeout, interval).Should(BeEmpty(), "a model that left the node and that no Pod uses is no longer reported")
	})

	It("Should delete no model folder while it cannot tell which models the Pods on the node use", func(ctx SpecContext) {
		stale := v1alpha1.GetStorageKey("hf://org/stale", nil)
		hold(ctx)
		Eventually(observed(ctx), timeout, interval).Should(BeTrue())

		restricted := namespace + "/restricted"
		deniedClaims.Store(restricted, true)
		DeferCleanup(func() { deniedClaims.Delete(restricted) })
		pod := podOn(ctx, worker, "restricted", "restricted")
		Eventually(observed(ctx), timeout, interval).Should(BeFalse(), "the controller evicts nothing from the node meanwhile")
		// A folder that the spec does not list, as after the controller evicted it. Its status is
		// empty again, but the LocalModelNode is not a new one.
		fsMock.mockModel(&MockFileInfo{name: stale, isDir: true})
		Consistently(hasFolder(stale), 3*time.Second, interval).Should(BeTrue(), "the Pod may use it")
		Expect(found(ctx)()).To(BeEmpty())

		deniedClaims.Delete(restricted)
		finishPod(ctx, pod)
		Eventually(observed(ctx), timeout, interval).Should(BeTrue())
		Eventually(hasFolder(stale), timeout, interval).Should(BeFalse(), "the folder goes once the node agent can tell that no Pod uses it")
	})

	It("Should report a model until its folder is gone", func(ctx SpecContext) {
		const uri = "hf://org/leaving"
		key := v1alpha1.GetStorageKey(uri, nil)
		fsMock.mockModel(&MockFileInfo{name: key, isDir: true})
		hold(ctx, uri)
		status := func() map[string]v1alpha1.ModelStatus {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return map[string]v1alpha1.ModelStatus{err.Error(): ""}
			}
			return localModelNode.Status.ModelStatus
		}
		Eventually(status, timeout, interval).Should(HaveKeyWithValue("model-0", v1alpha1.ModelDownloaded))

		// While it cannot tell which models the Pods use, the agent deletes no folder.
		restricted := namespace + "/restricted"
		deniedClaims.Store(restricted, true)
		DeferCleanup(func() { deniedClaims.Delete(restricted) })
		pod := podOn(ctx, worker, "restricted", "restricted")
		Eventually(observed(ctx), timeout, interval).Should(BeFalse())
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return err
			}
			localModelNode.Spec.LocalModels = []v1alpha1.LocalModelInfo{}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())
		Consistently(status, 3*time.Second, interval).Should(HaveKeyWithValue("model-0", v1alpha1.ModelDownloaded),
			"without it, the controller takes the agent off a node that left its groups")
		Expect(hasFolder(key)()).To(BeTrue())

		deniedClaims.Delete(restricted)
		finishPod(ctx, pod)
		Eventually(status, timeout, interval).Should(BeEmpty())
		Expect(hasFolder(key)()).To(BeFalse())
	})

	It("Should keep the folders it finds on a new LocalModelNode while the controller decides about them", func(ctx SpecContext) {
		shortGrace()
		const keptURI = "hf://org/kept"
		kept, orphan := v1alpha1.GetStorageKey(keptURI, nil), v1alpha1.GetStorageKey("hf://org/orphan", nil)
		// The node registered again: its disk holds models, and its LocalModelNode is new and empty.
		fsMock.mockModel(&MockFileInfo{name: kept, isDir: true})
		fsMock.mockModel(&MockFileInfo{name: orphan, isDir: true})
		hold(ctx)
		Eventually(found(ctx), timeout, interval).Should(ConsistOf(kept, orphan))
		Expect(hasFolder(kept)()).To(BeTrue())
		Expect(hasFolder(orphan)()).To(BeTrue())

		// The controller takes back the model of a cache.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return err
			}
			localModelNode.Spec.LocalModels = []v1alpha1.LocalModelInfo{{ModelName: "kept", SourceModelUri: keptURI, NodeGroup: worker}}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())
		Eventually(hasFolder(orphan), timeout, interval).Should(BeFalse(), "the folder that no cache has goes after the grace period")
		Eventually(found(ctx), timeout, interval).Should(BeEmpty())
		Expect(hasFolder(kept)()).To(BeTrue())
		Eventually(func() v1alpha1.ModelStatus {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return ""
			}
			return localModelNode.Status.ModelStatus["kept"]
		}, timeout, interval).Should(Equal(v1alpha1.ModelDownloaded), "a complete folder needs no download")
	})

	It("Should report a folder that it found until it is gone", func(ctx SpecContext) {
		shortGrace()
		orphan := v1alpha1.GetStorageKey("hf://org/undeletable", nil)
		fsMock.mockModel(&MockFileInfo{name: orphan, isDir: true})
		fsMock.undeletable.Store(orphan, true)
		DeferCleanup(func() { fsMock.undeletable.Delete(orphan) })
		hold(ctx)
		Eventually(found(ctx), timeout, interval).Should(ConsistOf(orphan))
		Consistently(found(ctx), 4*time.Second, interval).Should(ConsistOf(orphan),
			"without it, the controller takes the agent off a node that left its groups")

		fsMock.undeletable.Delete(orphan)
		Eventually(found(ctx), timeout, interval).Should(BeEmpty())
		Expect(hasFolder(orphan)()).To(BeFalse())
	})

	It("Should keep the folders it found while its cache has not caught up with its report", func(ctx SpecContext) {
		key := v1alpha1.GetStorageKey("hf://org/found-late", nil)
		fsMock.mockModel(&MockFileInfo{name: key, isDir: true})
		lagNodes.Store(true)
		DeferCleanup(func() {
			lagNodes.Store(false)
			lagged.Delete(worker)
		})
		hold(ctx)
		Eventually(found(ctx), timeout, interval).Should(ConsistOf(key))

		// The next pass, as the one that a new download Job starts a millisecond after the report.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return err
			}
			localModelNode.Annotations = map[string]string{"test/pass": "2"}
			return k8sClient.Update(ctx, localModelNode)
		})).To(Succeed())
		Consistently(hasFolder(key), 3*time.Second, interval).Should(BeTrue(),
			"a cache without the agent's report must not make the found folder look unknown")
		Expect(found(ctx)()).To(ConsistOf(key))
	})

	It("Should trust a complete folder whose status was lost, and remove a copy that no Job vouches for", func(ctx SpecContext) {
		const uri = "hf://org/trusted"
		key := v1alpha1.GetStorageKey(uri, nil)
		fsMock.mockModel(&MockFileInfo{name: key, isDir: true})
		// A finished copy whose download Job expired while a Pod read the folder.
		Expect(fsMock.prepareStaging(key)).To(Succeed())
		hold(ctx, uri)

		Eventually(fsMock.isStaged, timeout, interval).WithArguments(key).Should(BeFalse())
		Consistently(func() int {
			list := &batchv1.JobList{}
			if err := k8sClient.List(ctx, list, client.InNamespace("localmodelcache-jobs"), client.MatchingLabels{"node": worker, storageKeyLabel: key}); err != nil {
				return -1
			}
			return len(list.Items)
		}, 2*time.Second, interval).Should(BeZero(), "the complete folder is not downloaded again")
		Expect(hasFolder(key)()).To(BeTrue())
	})

	It("Should tell the Pods that wait for a model why its download failed", func(ctx SpecContext) {
		const uri = "hf://org/failing"
		key := v1alpha1.GetStorageKey(uri, nil)
		hold(ctx, uri)
		claimOf(ctx, "failing-gpu", root+"/models/"+key)
		waiting := podOn(ctx, worker, "waiting", "failing-gpu")
		running := podOn(ctx, worker, "running", "failing-gpu")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(running), running); err != nil {
				return err
			}
			running.Status.Phase = corev1.PodRunning
			return k8sClient.Status().Update(ctx, running)
		})).To(Succeed())
		// A reader of its own: the suite's scheme has no events.
		eventScheme := runtime.NewScheme()
		Expect(eventsv1.AddToScheme(eventScheme)).To(Succeed())
		reader, err := client.New(cfg, client.Options{Scheme: eventScheme})
		Expect(err).NotTo(HaveOccurred())
		podEvents := func(pod *corev1.Pod) func() ([]eventsv1.Event, error) {
			return func() ([]eventsv1.Event, error) {
				list := &eventsv1.EventList{}
				if err := reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
					return nil, err
				}
				return slices.DeleteFunc(list.Items, func(event eventsv1.Event) bool { return event.Regarding.UID != pod.UID }), nil
			}
		}

		var job batchv1.Job
		Eventually(func() int {
			list := &batchv1.JobList{}
			if err := k8sClient.List(ctx, list, client.InNamespace("localmodelcache-jobs"), client.MatchingLabels{"node": worker, storageKeyLabel: key}); err != nil {
				return 0
			}
			if len(list.Items) == 1 {
				job = list.Items[0]
			}
			return len(list.Items)
		}, timeout, interval).Should(Equal(1))
		Consistently(podEvents(waiting), 2*time.Second, interval).Should(BeEmpty(), "a download that runs has not failed")

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job); err != nil {
				return err
			}
			now := metav1.Now()
			job.Status.StartTime = &now
			job.Status.Failed = 7
			job.Status.Conditions = append(job.Status.Conditions,
				batchv1.JobCondition{
					Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, LastTransitionTime: now,
					Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit",
				},
				batchv1.JobCondition{
					Type: batchv1.JobFailed, Status: corev1.ConditionTrue, LastTransitionTime: now,
					Reason: "BackoffLimitExceeded", Message: "Job has reached the specified backoff limit",
				})
			return k8sClient.Status().Update(ctx, &job)
		})).To(Succeed())

		Eventually(podEvents(waiting), timeout, interval).Should(ConsistOf(SatisfyAll(
			HaveField("Type", corev1.EventTypeWarning),
			HaveField("Reason", ModelDownloadErrorReason),
			HaveField("ReportingController", "localmodelcache-node-agent"),
			HaveField("Related", HaveField("Name", job.Name)),
			HaveField("Note", SatisfyAll(
				HavePrefix("Waits for the model model-0 (hf://org/failing), whose download to node "+worker+" failed: "),
				ContainSubstring("its Job "+job.Name+" failed (BackoffLimitExceeded: Job has reached the specified backoff limit)"),
			)),
		)))
		Consistently(podEvents(running), 2*time.Second, interval).Should(BeEmpty(), "a Pod that runs does not wait for the model")
	})

	It("Should move a download into place only once it finished", func(ctx SpecContext) {
		const uri = "hf://org/staged"
		key := v1alpha1.GetStorageKey(uri, nil)
		hold(ctx, uri)

		var job batchv1.Job
		Eventually(func() int {
			list := &batchv1.JobList{}
			if err := k8sClient.List(ctx, list, client.InNamespace("localmodelcache-jobs"), client.MatchingLabels{"node": worker}); err != nil {
				return 0
			}
			list.Items = slices.DeleteFunc(list.Items, func(job batchv1.Job) bool { return job.Labels[storageKeyLabel] != key })
			if len(list.Items) == 1 {
				job = list.Items[0]
			}
			return len(list.Items)
		}, timeout, interval).Should(Equal(1))
		Expect(fsMock.isStaged(key)).To(BeTrue(), "the download writes to its staging folder")
		Consistently(hasFolder(key), time.Second, interval).Should(BeFalse(), "workloads do not see a model that is half downloaded")

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(&job), &job); err != nil {
				return err
			}
			job.Status.Succeeded = 1
			return k8sClient.Status().Update(ctx, &job)
		})).To(Succeed())
		Eventually(hasFolder(key), timeout, interval).Should(BeTrue())
		Expect(fsMock.isStaged(key)).To(BeFalse())
		Eventually(func() v1alpha1.ModelStatus {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, client.ObjectKey{Name: worker}, localModelNode); err != nil {
				return ""
			}
			return localModelNode.Status.ModelStatus["model-0"]
		}, timeout, interval).Should(Equal(v1alpha1.ModelDownloaded))
	})
})
