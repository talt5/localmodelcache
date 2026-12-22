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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

var _ = Describe("Node agent", func() {
	const (
		timeout  = time.Second * 10
		interval = time.Millisecond * 100
	)

	var suffix int64
	var agent *appsv1.DaemonSet
	unique := func(name string) string { return fmt.Sprintf("%s-%d", name, suffix) }
	create := func(ctx SpecContext, obj client.Object) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(func(ctx SpecContext) { Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed()) })
	}
	BeforeEach(func(ctx SpecContext) {
		suffix = time.Now().UnixNano()
		// As the chart of v0.7 installed it.
		labels := map[string]string{"control-plane": constants.NodeAgentDaemonSetName}
		agent = &appsv1.DaemonSet{
			ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.NodeAgentDaemonSetName},
			Spec: appsv1.DaemonSetSpec{
				Selector: &metav1.LabelSelector{MatchLabels: labels},
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: corev1.PodSpec{
					NodeSelector: map[string]string{"local.cache.ai/node": "worker"},
					Containers:   []corev1.Container{{Name: "manager", Image: "agent"}},
				}},
			},
		}
		create(ctx, agent)
	})

	pool := func(value string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{value}}}}
	}
	named := func(node string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}
	}
	nodeGroup := func(name string, tolerations []corev1.Toleration, terms ...corev1.NodeSelectorTerm) *v1alpha1.LocalModelNodeGroup {
		return &v1alpha1.LocalModelNodeGroup{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: v1alpha1.LocalModelNodeGroupSpec{
				StorageLimit: resource.MustParse("10Gi"),
				PersistentVolumeSpec: corev1.PersistentVolumeSpec{
					AccessModes:            []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Capacity:               corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
					PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/models"}},
					NodeAffinity:           &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: terms}},
				},
				PersistentVolumeClaimSpec: corev1.PersistentVolumeClaimSpec{
					AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
					Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")}},
				},
				Tolerations: tolerations,
			},
		}
	}
	placement := func(ctx SpecContext) func() corev1.PodSpec {
		return func() corev1.PodSpec {
			current := &appsv1.DaemonSet{}
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(agent), current); err != nil {
				return corev1.PodSpec{}
			}
			return current.Spec.Template.Spec
		}
	}
	terms := func(ctx SpecContext) func() []corev1.NodeSelectorTerm {
		return func() []corev1.NodeSelectorTerm {
			spec := placement(ctx)()
			if len(spec.NodeSelector) > 0 || spec.Affinity == nil || spec.Affinity.NodeAffinity == nil ||
				spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
				return nil // It would run on other nodes than those of the terms.
			}
			return spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
		}
	}
	tolerations := func(ctx SpecContext) func() []corev1.Toleration {
		return func() []corev1.Toleration { return placement(ctx)().Tolerations }
	}
	nowhere := corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{
		Key: "local.cache.ai/node-agent", Operator: corev1.NodeSelectorOpIn, Values: []string{"disabled"},
	}}}

	It("Should run on the nodes of the groups there are, with their tolerations", func(ctx SpecContext) {
		Eventually(terms(ctx), timeout, interval).Should(Equal([]corev1.NodeSelectorTerm{nowhere}), "there are no groups yet")

		// What the API server refuses in the DaemonSet must not hold up the other group.
		invalid := func(key string, operator corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorTerm {
			return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: operator, Values: values}}}
		}
		field := named("x")
		field.MatchFields[0].Key = "metadata.uid"
		fields := named("x")
		fields.MatchFields[0].Values = []string{"x", "y"}
		seconds := int64(5)
		create(ctx, nodeGroup(unique("invalid"), []corev1.Toleration{
			{},
			{Key: "a", Operator: "In"},
			{Key: "a b", Operator: corev1.TolerationOpExists},
			{Key: "a", Value: "b c"},
			{Key: "a", Effect: "Never"},
			{Key: "a", Operator: corev1.TolerationOpExists, Value: "b"},
			{Key: "a", TolerationSeconds: &seconds},
		}, corev1.NodeSelectorTerm{}, field, fields, invalid("a", "Is", "b"), invalid("a", corev1.NodeSelectorOpIn), invalid("a b", corev1.NodeSelectorOpExists),
			invalid("a", corev1.NodeSelectorOpExists, "b"), invalid("a", corev1.NodeSelectorOpGt, "b"), invalid("a", corev1.NodeSelectorOpIn, "b c")))
		gpu := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
		group := nodeGroup(unique("gpu"), []corev1.Toleration{gpu}, pool("gpu"), named("one"))
		create(ctx, group)
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(pool("gpu"), named("one")))
		Expect(tolerations(ctx)()).To(Equal([]corev1.Toleration{gpu}))

		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(group), group); err != nil {
				return err
			}
			group.Spec.PersistentVolumeSpec.NodeAffinity.Required.NodeSelectorTerms = []corev1.NodeSelectorTerm{pool("other")}
			group.Spec.Tolerations = nil
			return k8sClient.Update(ctx, group)
		})).To(Succeed())
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(pool("other")))
		Expect(tolerations(ctx)()).To(BeEmpty())

		Expect(k8sClient.Delete(ctx, group)).To(Succeed())
		Eventually(terms(ctx), timeout, interval).Should(Equal([]corev1.NodeSelectorTerm{nowhere}))
	})

	It("Should take the tolerations of the settings, and set again what something else resets", func(ctx SpecContext) {
		create(ctx, nodeGroup(unique("gpu"), nil, pool("gpu")))
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(pool("gpu")))

		configMap := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName}}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(configMap), configMap)).To(Succeed())
		before := configMap.Data["localModel"]
		set := func(ctx SpecContext, localModel string) {
			GinkgoHelper()
			configMap.Data["localModel"] = localModel
			Expect(k8sClient.Update(ctx, configMap)).To(Succeed())
		}
		DeferCleanup(func(ctx SpecContext) { set(ctx, before) })
		set(ctx, `{"jobNamespace": "localmodelcache-jobs", "tolerations": [{"key": "team", "value": "ml"}]}`)
		team := []corev1.Toleration{{Key: "team", Value: "ml"}}
		Eventually(tolerations(ctx), timeout, interval).Should(Equal(team))

		// As a Helm rollback does.
		Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(agent), agent); err != nil {
				return err
			}
			spec := &agent.Spec.Template.Spec
			spec.NodeSelector, spec.Affinity, spec.Tolerations = map[string]string{"local.cache.ai/node": "worker"}, nil, nil
			return k8sClient.Update(ctx, agent)
		})).To(Succeed())
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(pool("gpu")))
		Expect(tolerations(ctx)()).To(Equal(team))
	})

	It("Should stay on a node that left its group until its models are gone", func(ctx SpecContext) {
		group, worker := unique("group"), unique("worker")
		gpu := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists}
		deleted := nodeGroup(group, []corev1.Toleration{gpu}, pool(group))
		create(ctx, deleted)
		create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: worker, Labels: map[string]string{"pool": group}}})
		cache := &v1alpha1.LocalModelCache{
			ObjectMeta: metav1.ObjectMeta{Name: unique("cache"), Labels: map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}},
			Spec:       v1alpha1.LocalModelCacheSpec{SourceModelUri: "hf://org/" + unique("cache"), ModelSize: resource.MustParse("1Gi"), NodeGroups: []string{group}},
		}
		create(ctx, cache)
		localModelNode := &v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: worker}}
		held := func() []v1alpha1.LocalModelInfo {
			if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
				return nil
			}
			return localModelNode.Spec.LocalModels
		}
		// What the node agent reports.
		report := func(status map[string]v1alpha1.ModelStatus) {
			GinkgoHelper()
			Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(localModelNode), localModelNode); err != nil {
					return err
				}
				localModelNode.Status.ModelStatus = status
				return k8sClient.Status().Update(ctx, localModelNode)
			})).To(Succeed())
		}
		Eventually(held, timeout, interval).Should(HaveLen(1))
		report(map[string]v1alpha1.ModelStatus{cache.Name: v1alpha1.ModelDownloaded})
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(pool(group)))

		Expect(k8sClient.Delete(ctx, deleted)).To(Succeed())
		Eventually(terms(ctx), timeout, interval).Should(ConsistOf(named(worker)))
		Expect(tolerations(ctx)()).To(Equal([]corev1.Toleration{gpu}), "the node still has the taint")

		Expect(k8sClient.Delete(ctx, cache)).To(Succeed())
		Eventually(held, timeout, interval).Should(BeEmpty())
		Consistently(terms(ctx), time.Second, interval).Should(ConsistOf(named(worker)), "the agent has yet to delete the files")

		report(nil)
		Eventually(terms(ctx), timeout, interval).Should(Equal([]corev1.NodeSelectorTerm{nowhere}))
		Expect(tolerations(ctx)()).To(BeEmpty())
	})
})
