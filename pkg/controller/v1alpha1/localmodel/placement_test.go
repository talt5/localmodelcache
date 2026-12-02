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

package localmodel

import (
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	eventsv1 "k8s.io/api/events/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

// Only the controller runs here. The specs report the Pods on a node as its node agent would, in
// the status of its LocalModelNode.
var _ = Describe("Where models are downloaded", func() {
	const (
		timeout    = time.Second * 10
		interval   = time.Millisecond * 100
		groupLabel = "test/placement-group"
	)

	var suffix int64
	BeforeEach(func() { suffix = time.Now().UnixNano() })
	unique := func(name string) string { return fmt.Sprintf("%s-%d", name, suffix) }

	create := func(ctx SpecContext, obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj, client.GracePeriodSeconds(0)))).To(Succeed())
			if _, ok := obj.(*corev1.Namespace); ok {
				return // Nothing removes namespaces in envtest.
			}
			Eventually(func() bool {
				return errors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj))
			}, timeout, interval).Should(BeTrue())
		})
	}
	nodeGroup := func(name string, limit string, eviction *v1alpha1.LocalModelEviction) *v1alpha1.LocalModelNodeGroup {
		return &v1alpha1.LocalModelNodeGroup{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.LocalModelNodeGroupSpec{
				StorageLimit: resource.MustParse(limit),
				Eviction:     eviction,
				PersistentVolumeSpec: corev1.PersistentVolumeSpec{
					AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")},
					StorageClassName:       "standard",
					PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/models"}},
					NodeAffinity: &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
						MatchExpressions: []corev1.NodeSelectorRequirement{{Key: groupLabel, Operator: corev1.NodeSelectorOpIn, Values: []string{name}}},
					}}}},
				},
				PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("2Gi")}},
				},
			},
		}
	}
	node := func(name, group string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{groupLabel: group}},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		}
	}
	namespaceCache := func(namespace, name, group string, pinned bool) *v1alpha1.LocalModelNamespaceCache {
		cache := &v1alpha1.LocalModelNamespaceCache{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: v1alpha1.LocalModelNamespaceCacheSpec{
				SourceModelUri: "hf://org/" + name, ModelSize: resource.MustParse("1Gi"), NodeGroups: []string{group},
			},
		}
		if pinned {
			cache.Labels = map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}
		}
		return cache
	}
	held := func(ctx SpecContext, node string) func() []string {
		return func() []string {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: node}, localModelNode); errors.IsNotFound(err) {
				return []string{}
			} else if err != nil {
				return []string{err.Error()}
			}
			names := []string{}
			for i := range localModelNode.Spec.LocalModels {
				names = append(names, localModelNode.Spec.LocalModels[i].GetStatusKey())
			}
			return names
		}
	}
	nodesOf := func(ctx SpecContext, cache *v1alpha1.LocalModelNamespaceCache) func() map[string]v1alpha1.NodeStatus {
		return func() map[string]v1alpha1.NodeStatus {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(cache), cache); err != nil {
				return nil
			}
			return cache.Status.NodeStatus
		}
	}
	// report writes what the node agent of a node reports: the Pods on it that use each cache's model.
	// observed is false for an agent that does not report usage.
	report := func(ctx SpecContext, node string, observed bool, pods map[*v1alpha1.LocalModelNamespaceCache]int32) {
		GinkgoHelper()
		localModelNode := &v1alpha1.LocalModelNode{}
		Eventually(func() error { return k8sClient.Get(ctx, types.NamespacedName{Name: node}, localModelNode) }, timeout, interval).
			Should(Succeed(), "every node of a group gets a LocalModelNode, where its node agent reports")
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: node}, localModelNode); err != nil {
				return err
			}
			previous := map[string]v1alpha1.ModelUsage{}
			for _, use := range localModelNode.Status.ModelUsage {
				previous[use.StorageKey] = use
			}
			localModelNode.Status.ModelUsage = nil
			for cache, count := range pods {
				use := previous[cache.Spec.StorageKey()]
				use.StorageKey, use.Pods = cache.Spec.StorageKey(), count
				if count == 0 {
					now := metav1.Now()
					use.LastUsedTime = &now
				}
				localModelNode.Status.ModelUsage = append(localModelNode.Status.ModelUsage, use)
			}
			localModelNode.Status.UsageObservedTime = nil
			if observed {
				now := metav1.Now()
				localModelNode.Status.UsageObservedTime = &now
			}
			return k8sClient.Status().Update(ctx, localModelNode)
		})).To(Succeed())
	}
	// found writes the complete model folders that the node agent of a node finds on its disk and its
	// spec does not list.
	found := func(ctx SpecContext, node string, keys ...string) {
		GinkgoHelper()
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: node}, localModelNode); err != nil {
				return err
			}
			localModelNode.Status.FoundModels = nil
			for _, key := range keys {
				localModelNode.Status.FoundModels = append(localModelNode.Status.FoundModels, v1alpha1.FoundModel{StorageKey: key, FoundTime: metav1.Now()})
			}
			return k8sClient.Status().Update(ctx, localModelNode)
		})).To(Succeed())
	}
	// eventsOf reads the events of a cache with a client of its own: the suite's scheme has no events.
	eventsOf := func(ctx SpecContext, cache *v1alpha1.LocalModelNamespaceCache, reason string) func() []string {
		GinkgoHelper()
		scheme := runtime.NewScheme()
		Expect(eventsv1.AddToScheme(scheme)).To(Succeed())
		reader, err := client.New(cfg, client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())
		return func() []string {
			list := &eventsv1.EventList{}
			if err := reader.List(ctx, list, client.InNamespace(cache.Namespace)); err != nil {
				return []string{err.Error()}
			}
			notes := []string{}
			for _, event := range list.Items {
				if event.Regarding.Name == cache.Name && event.Reason == reason {
					notes = append(notes, event.Note)
				}
			}
			return notes
		}
	}

	It("Should default to LeastRecentlyUsed and download only pinned models to every node", func(ctx SpecContext) {
		group, first, second, namespace := unique("gpu"), unique("first"), unique("second"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		created := nodeGroup(group, "10Gi", nil)
		create(ctx, created)
		Expect(created.Spec.Eviction).To(Equal(&v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(first, group))
		create(ctx, node(second, group))
		pinned, onDemand := namespaceCache(namespace, "pinned", group, true), namespaceCache(namespace, "on-demand", group, false)
		create(ctx, pinned)
		create(ctx, onDemand)

		Eventually(held(ctx, first), timeout, interval).Should(Equal([]string{namespace + "/pinned"}))
		Eventually(held(ctx, second), timeout, interval).Should(Equal([]string{namespace + "/pinned"}))
		Eventually(nodesOf(ctx, onDemand), timeout, interval).Should(Equal(map[string]v1alpha1.NodeStatus{
			first: v1alpha1.NodeModelOnDemand, second: v1alpha1.NodeModelOnDemand,
		}))
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(onDemand), onDemand)).To(Succeed())
			g.Expect(onDemand.Status.ModelCopies).To(Equal(&v1alpha1.ModelCopies{}), "nodes that do not need the model are not counted")
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(created), created)).To(Succeed())
			g.Expect(created.Status.Used.String()).To(Equal("1Gi"))
			g.Expect(created.Status.Available.String()).To(Equal("9Gi"))
			g.Expect(created.Status.Nodes).To(HaveLen(2))
		}, timeout, interval).Should(Succeed())
	})

	It("Should download a model to the node where a Pod needs it, and keep it there", func(ctx SpecContext) {
		group, first, second, namespace := unique("gpu"), unique("first"), unique("second"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "10Gi", nil))
		create(ctx, node(first, group))
		create(ctx, node(second, group))
		model := namespaceCache(namespace, "model", group, false)
		create(ctx, model)
		Eventually(nodesOf(ctx, model), timeout, interval).Should(HaveLen(2))

		report(ctx, first, true, map[*v1alpha1.LocalModelNamespaceCache]int32{model: 1})
		Eventually(held(ctx, first), timeout, interval).Should(Equal([]string{namespace + "/model"}))
		Eventually(nodesOf(ctx, model), timeout, interval).Should(Equal(map[string]v1alpha1.NodeStatus{
			first: v1alpha1.NodeModelDownloadPending, second: v1alpha1.NodeModelOnDemand,
		}))
		Expect(held(ctx, second)()).To(BeEmpty())

		report(ctx, first, true, map[*v1alpha1.LocalModelNamespaceCache]int32{model: 0})
		Consistently(held(ctx, first), 2*time.Second, interval).Should(Equal([]string{namespace + "/model"}),
			"a model stays on the node after its Pods stop")
	})

	It("Should take back the models that the node agent finds on a node that registered again", func(ctx SpecContext) {
		group, worker, namespace := unique("gpu"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "10Gi", nil))
		create(ctx, node(worker, group))
		model := namespaceCache(namespace, "model", group, false)
		create(ctx, model)
		report(ctx, worker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{model: 1})
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/model"}))
		report(ctx, worker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{model: 0})

		// The node registered again: its LocalModelNode is new, and its disk still holds the model.
		localModelNode := &v1alpha1.LocalModelNode{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: worker}, localModelNode)).To(Succeed())
		previous := localModelNode.UID
		Expect(k8sClient.Delete(ctx, localModelNode)).To(Succeed())
		Eventually(func() types.UID {
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: worker}, localModelNode); err != nil {
				return previous
			}
			return localModelNode.UID
		}, timeout, interval).ShouldNot(Equal(previous))
		Expect(held(ctx, worker)()).To(BeEmpty(), "nothing asks for an idle model that no cache pins")

		found(ctx, worker, model.Spec.StorageKey(), "orphan")
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/model"}),
			"the model that the node agent found counts again, and a folder of no cache does not")
	})

	It("Should evict an idle model from the full node only", func(ctx SpecContext) {
		group, first, second, namespace := unique("gpu"), unique("first"), unique("second"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "1Gi", nil))
		create(ctx, node(first, group))
		create(ctx, node(second, group))
		old, next := namespaceCache(namespace, "old", group, false), namespaceCache(namespace, "next", group, false)
		create(ctx, old)
		create(ctx, next)
		report(ctx, first, true, map[*v1alpha1.LocalModelNamespaceCache]int32{old: 1})
		report(ctx, second, true, map[*v1alpha1.LocalModelNamespaceCache]int32{old: 1})
		Eventually(held(ctx, first), timeout, interval).Should(Equal([]string{namespace + "/old"}))
		Eventually(held(ctx, second), timeout, interval).Should(Equal([]string{namespace + "/old"}))

		report(ctx, first, true, map[*v1alpha1.LocalModelNamespaceCache]int32{old: 0, next: 1})
		Eventually(held(ctx, first), timeout, interval).Should(Equal([]string{namespace + "/next"}))
		Consistently(held(ctx, second), time.Second, interval).Should(Equal([]string{namespace + "/old"}))
		Eventually(eventsOf(ctx, old, "Evicted"), timeout, interval).Should(ContainElement(
			fmt.Sprintf("Removed from node %s to make room for hf://org/next (1Gi) (LocalModelNodeGroup %s, policy LeastRecentlyUsed)", first, group)))
	})

	It("Should make a Pod's model wait while the others are in use", func(ctx SpecContext) {
		group, worker, namespace := unique("gpu"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "1Gi", nil))
		create(ctx, node(worker, group))
		used, waits := namespaceCache(namespace, "used", group, false), namespaceCache(namespace, "waits", group, false)
		create(ctx, used)
		create(ctx, waits)
		report(ctx, worker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{used: 1})
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/used"}))

		report(ctx, worker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{used: 1, waits: 1})
		Eventually(nodesOf(ctx, waits), timeout, interval).Should(Equal(map[string]v1alpha1.NodeStatus{worker: v1alpha1.NodeModelDownloadPending}))
		Eventually(eventsOf(ctx, waits, "WaitingForSpace"), timeout, interval).Should(ContainElement(
			fmt.Sprintf("No room on node %s within the storageLimit 1Gi of LocalModelNodeGroup %s. In use or pinned there: hf://org/used (1Gi)", worker, group)))
		Consistently(held(ctx, worker), time.Second, interval).Should(Equal([]string{namespace + "/used"}))

		report(ctx, worker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{used: 0, waits: 1})
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/waits"}))
	})

	It("Should evict nothing with policy None, or before the node agent reports", func(ctx SpecContext) {
		none, open, namespace := unique("none"), unique("open"), unique("ns")
		noneWorker, openWorker := unique("none-worker"), unique("open-worker")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(none, "1Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyNone}))
		create(ctx, nodeGroup(open, "1Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(noneWorker, none))
		create(ctx, node(openWorker, open))
		kept, wanted := namespaceCache(namespace, "kept", none, false), namespaceCache(namespace, "wanted", none, false)
		create(ctx, kept)
		create(ctx, wanted)
		idle, pinned := namespaceCache(namespace, "idle", open, false), namespaceCache(namespace, "late-pin", open, false)
		create(ctx, idle)
		create(ctx, pinned)

		report(ctx, noneWorker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{kept: 1})
		Eventually(held(ctx, noneWorker), timeout, interval).Should(Equal([]string{namespace + "/kept"}))
		report(ctx, noneWorker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{kept: 0, wanted: 1})
		Consistently(held(ctx, noneWorker), 2*time.Second, interval).Should(Equal([]string{namespace + "/kept"}))

		report(ctx, openWorker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{idle: 1})
		Eventually(held(ctx, openWorker), timeout, interval).Should(Equal([]string{namespace + "/idle"}))
		report(ctx, openWorker, false, map[*v1alpha1.LocalModelNamespaceCache]int32{idle: 0})
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(pinned), pinned); err != nil {
				return err
			}
			pinned.Labels = map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}
			return k8sClient.Update(ctx, pinned)
		})).To(Succeed())
		Consistently(held(ctx, openWorker), 2*time.Second, interval).Should(Equal([]string{namespace + "/idle"}),
			"a node agent that does not report which models Pods use may not lose them")
		report(ctx, openWorker, true, map[*v1alpha1.LocalModelNamespaceCache]int32{idle: 0})
		Eventually(held(ctx, openWorker), timeout, interval).Should(Equal([]string{namespace + "/late-pin"}))
	})
})
