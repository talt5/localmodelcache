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
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

var _ = Describe("Node groups that evict models", func() {
	const (
		timeout    = time.Second * 10
		interval   = time.Millisecond * 100
		groupLabel = "test/eviction-group"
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
	namespaceCache := func(namespace, name, group string) *v1alpha1.LocalModelNamespaceCache {
		return &v1alpha1.LocalModelNamespaceCache{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
			Spec: v1alpha1.LocalModelNamespaceCacheSpec{
				SourceModelUri: "hf://org/" + name, ModelSize: resource.MustParse("1Gi"), NodeGroups: []string{group},
			},
		}
	}
	// pod mounts the claim of a cache on the group. Nothing runs it in envtest, so it stays Pending.
	pod := func(cache *v1alpha1.LocalModelNamespaceCache, group string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: cache.Namespace, Name: "vllm-" + cache.Name},
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "vllm", Image: "vllm"}},
				Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: localmodelcache.ClaimName(cache.Name, group), ReadOnly: true,
				}}}},
			},
		}
	}
	held := func(ctx SpecContext, node string) func() []string {
		return func() []string {
			localModelNode := &v1alpha1.LocalModelNode{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: node}, localModelNode); err != nil {
				return []string{err.Error()}
			}
			names := []string{}
			for i := range localModelNode.Spec.LocalModels {
				names = append(names, localModelNode.Spec.LocalModels[i].GetStatusKey())
			}
			return names
		}
	}
	stateOf := func(ctx SpecContext, group string, cache *v1alpha1.LocalModelNamespaceCache) func() v1alpha1.NodeGroupModelState {
		return func() v1alpha1.NodeGroupModelState {
			nodeGroup := &v1alpha1.LocalModelNodeGroup{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: group}, nodeGroup); err != nil {
				return v1alpha1.NodeGroupModelState(err.Error())
			}
			for _, model := range nodeGroup.Status.Models {
				if model.StorageKey == cache.Spec.StorageKey() {
					return model.State
				}
			}
			return ""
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

	// afterTheSecondOf waits until the second in which the object was created has passed. A model
	// takes room only from models cached in an earlier second.
	afterTheSecondOf := func(ctx SpecContext, obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj)).To(Succeed())
		next := obj.GetCreationTimestamp().Add(time.Second)
		Eventually(func() bool { return time.Now().After(next) }, 2*time.Second, 10*time.Millisecond).Should(BeTrue())
	}
	// record watches the LocalModelNode of a node, and returns the models of each version of it since.
	record := func(ctx SpecContext, node string) func() [][]string {
		GinkgoHelper()
		watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: testScheme})
		Expect(err).NotTo(HaveOccurred())
		events, err := watcher.Watch(ctx, &v1alpha1.LocalModelNodeList{}, client.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("metadata.name", node)})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(events.Stop)
		var lock sync.Mutex
		versions := [][]string{}
		go func() {
			defer GinkgoRecover()
			for event := range events.ResultChan() {
				localModelNode, ok := event.Object.(*v1alpha1.LocalModelNode)
				if !ok || (event.Type != watch.Added && event.Type != watch.Modified) {
					continue
				}
				names := []string{}
				for i := range localModelNode.Spec.LocalModels {
					names = append(names, localModelNode.Spec.LocalModels[i].GetStatusKey())
				}
				lock.Lock()
				versions = append(versions, names)
				lock.Unlock()
			}
		}()
		return func() [][]string {
			lock.Lock()
			defer lock.Unlock()
			return append([][]string{}, versions...)
		}
	}

	It("Should default to policy None and report the used space", func(ctx SpecContext) {
		group, worker, namespace := unique("default"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		created := nodeGroup(group, "1Gi", nil)
		create(ctx, created)
		Expect(created.Spec.Eviction).To(Equal(&v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyNone}))
		create(ctx, node(worker, group))
		first, second := namespaceCache(namespace, unique("first"), group), namespaceCache(namespace, unique("second"), group)
		create(ctx, first)
		create(ctx, second)

		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/" + first.Name, namespace + "/" + second.Name}),
			"without eviction the controller places every cache, even over the limit")
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(created), created)).To(Succeed())
			g.Expect(created.Status.Used.String()).To(Equal("2Gi"))
			g.Expect(created.Status.Available.String()).To(Equal("0"))
			g.Expect(created.Status.Models).To(BeNil())
		}, timeout, interval).Should(Succeed())
	})

	It("Should evict an idle model for a new one, keep the models in use and pinned, and bring it back for a Pod", func(ctx SpecContext) {
		group, worker, namespace := unique("lru"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "3Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(worker, group))
		idle, pinned, used := namespaceCache(namespace, "idle", group), namespaceCache(namespace, "pinned", group), namespaceCache(namespace, "used", group)
		pinned.Labels = map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}
		for _, cache := range []*v1alpha1.LocalModelNamespaceCache{idle, pinned, used} {
			create(ctx, cache)
		}
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/idle", namespace + "/pinned", namespace + "/used"}))
		create(ctx, pod(used, group))
		Eventually(stateOf(ctx, group, used), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelInUse))
		Eventually(stateOf(ctx, group, idle), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelIdle))

		afterTheSecondOf(ctx, used)
		added := namespaceCache(namespace, "added", group)
		create(ctx, added)
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/added", namespace + "/pinned", namespace + "/used"}),
			"the idle model leaves the node, the pinned one and the one in use stay")
		Expect(stateOf(ctx, group, idle)()).To(Equal(v1alpha1.NodeGroupModelEvicted))
		Eventually(nodesOf(ctx, idle), timeout, interval).Should(Equal(map[string]v1alpha1.NodeStatus{worker: v1alpha1.NodeEvicted}))
		Consistently(held(ctx, worker), 2*usageCheckInterval, interval).Should(HaveLen(3), "an evicted model stays evicted while nothing asks for it")

		create(ctx, pod(idle, group))
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/idle", namespace + "/pinned", namespace + "/used"}),
			"a Pod that mounts the evicted model brings it back, in place of the model nothing uses")
		Expect(stateOf(ctx, group, added)()).To(Equal(v1alpha1.NodeGroupModelEvicted))
		Eventually(nodesOf(ctx, idle), timeout, interval).Should(Equal(map[string]v1alpha1.NodeStatus{worker: v1alpha1.NodeDownloadPending}))
	})

	It("Should place a new model only once the model it replaces left the node", func(ctx SpecContext) {
		group, worker, namespace := unique("swap"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "2Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(worker, group))
		first, second := namespaceCache(namespace, "first", group), namespaceCache(namespace, "second", group)
		create(ctx, first)
		Eventually(stateOf(ctx, group, first), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelIdle))
		create(ctx, second)
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/first", namespace + "/second"}))

		versions := record(ctx, worker)
		afterTheSecondOf(ctx, second)
		third := namespaceCache(namespace, "third", group)
		create(ctx, third)
		// first and second tie on recency when they were created in the same second.
		Eventually(held(ctx, worker), timeout, interval).Should(And(HaveLen(2), ContainElement(namespace+"/third")))
		Expect(versions()).NotTo(ContainElement(HaveLen(3)), "the node never holds the new model next to the one it replaces")
	})

	It("Should keep a model that waits for room off the nodes", func(ctx SpecContext) {
		group, worker, namespace := unique("full"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "2Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(worker, group))
		used, pinned := namespaceCache(namespace, "used", group), namespaceCache(namespace, "pinned", group)
		pinned.Labels = map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}
		create(ctx, used)
		create(ctx, pinned)
		create(ctx, pod(used, group))
		Eventually(stateOf(ctx, group, used), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelInUse))
		Eventually(held(ctx, worker), timeout, interval).Should(Equal([]string{namespace + "/pinned", namespace + "/used"}))

		versions := record(ctx, worker)
		waiting := namespaceCache(namespace, "waiting", group)
		create(ctx, waiting)
		Eventually(stateOf(ctx, group, waiting), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelPending))
		Consistently(held(ctx, worker), 2*usageCheckInterval, interval).Should(Equal([]string{namespace + "/pinned", namespace + "/used"}))
		Expect(versions()).NotTo(ContainElement(ContainElement(namespace+"/waiting")), "the model that waits is never placed")
	})

	It("Should make the second of two caches created together wait for room", func(ctx SpecContext) {
		group, worker, namespace := unique("race"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		create(ctx, nodeGroup(group, "2Gi", &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}))
		create(ctx, node(worker, group))
		used := namespaceCache(namespace, "used", group)
		create(ctx, used)
		create(ctx, pod(used, group))
		Eventually(stateOf(ctx, group, used), timeout, interval).Should(Equal(v1alpha1.NodeGroupModelInUse))

		versions := record(ctx, worker)
		// Both in one second, as when the webhook admits them without seeing each other.
		Eventually(func() int { return time.Now().Nanosecond() }, 2*time.Second, time.Millisecond).Should(BeNumerically("<", int(200*time.Millisecond)))
		first, second := namespaceCache(namespace, "first", group), namespaceCache(namespace, "second", group)
		create(ctx, first)
		create(ctx, second)
		Expect(first.CreationTimestamp).To(Equal(second.CreationTimestamp), "the caches were created in the same second")

		states := func() []v1alpha1.NodeGroupModelState {
			return []v1alpha1.NodeGroupModelState{stateOf(ctx, group, first)(), stateOf(ctx, group, second)()}
		}
		Eventually(states, timeout, interval).Should(ConsistOf(v1alpha1.NodeGroupModelIdle, v1alpha1.NodeGroupModelPending))
		Consistently(states, 2*usageCheckInterval, interval).Should(ConsistOf(v1alpha1.NodeGroupModelIdle, v1alpha1.NodeGroupModelPending),
			"neither evicts the other")
		Eventually(held(ctx, worker), timeout, interval).Should(HaveLen(2))
		for _, version := range versions() {
			Expect(version).NotTo(ContainElements(namespace+"/first", namespace+"/second"), "the node never holds both: %v", versions())
		}
	})

	It("Should count the models on the nodes when eviction is turned on", func(ctx SpecContext) {
		group, worker, namespace := unique("on"), unique("worker"), unique("ns")
		create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		created := nodeGroup(group, "2Gi", nil)
		create(ctx, created)
		create(ctx, node(worker, group))
		caches := []*v1alpha1.LocalModelNamespaceCache{
			namespaceCache(namespace, "one", group), namespaceCache(namespace, "two", group), namespaceCache(namespace, "three", group),
		}
		for _, cache := range caches {
			create(ctx, cache)
		}
		Eventually(held(ctx, worker), timeout, interval).Should(HaveLen(3), "without eviction the node holds every model")

		versions := record(ctx, worker)
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(created), created)).To(Succeed())
		created.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}
		Expect(k8sClient.Update(ctx, created)).To(Succeed())
		Eventually(held(ctx, worker), timeout, interval).Should(HaveLen(2), "one model leaves to bring the group within its limit")
		Eventually(func(g Gomega) {
			states := make([]v1alpha1.NodeGroupModelState, 0, len(caches))
			for _, cache := range caches {
				states = append(states, stateOf(ctx, group, cache)())
			}
			g.Expect(states).To(ConsistOf(v1alpha1.NodeGroupModelEvicted, v1alpha1.NodeGroupModelIdle, v1alpha1.NodeGroupModelIdle))
		}, timeout, interval).Should(Succeed())
		Consistently(held(ctx, worker), 2*usageCheckInterval, interval).Should(HaveLen(2))
		for _, version := range versions() {
			Expect(len(version)).To(BeNumerically(">=", 2), "the models stay on the node until the group counted them: %v", versions())
		}
	})
})
