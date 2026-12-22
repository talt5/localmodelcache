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
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

func TestNodeAgentReconciler(t *testing.T) {
	label := func(key string, operator corev1.NodeSelectorOperator, values ...string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: key, Operator: operator, Values: values}}}
	}
	name := func(node string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{node}}}}
	}
	inGroup := func(group string) corev1.NodeSelectorTerm { return label("group", corev1.NodeSelectorOpIn, group) }
	nowhere := label(nodeAgentDisabledKey, corev1.NodeSelectorOpIn, "disabled")
	gpu := corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	team := corev1.Toleration{Key: "team", Value: "ml"}

	groupOf := func(name string, terms ...corev1.NodeSelectorTerm) *v1alpha1.LocalModelNodeGroup {
		group := testNodeGroup(name)
		group.Spec.PersistentVolumeSpec.NodeAffinity.Required.NodeSelectorTerms = terms
		return group
	}
	tolerating := func(group *v1alpha1.LocalModelNodeGroup, tolerations ...corev1.Toleration) *v1alpha1.LocalModelNodeGroup {
		group.Spec.Tolerations = tolerations
		return group
	}
	withoutAffinity := testNodeGroup("without-affinity")
	withoutAffinity.Spec.PersistentVolumeSpec.NodeAffinity = nil
	models := func(node string, status v1alpha1.LocalModelNodeStatus) *v1alpha1.LocalModelNode {
		return &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: node},
			// Listed for a node where no agent may ever have run.
			Spec:   v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{{ModelName: "model", SourceModelUri: testSourceModelUri, NodeGroup: "a"}}},
			Status: status,
		}
	}
	downloaded := v1alpha1.LocalModelNodeStatus{ModelStatus: map[string]v1alpha1.ModelStatus{"model": v1alpha1.ModelDownloaded}}
	tainted := func(node *corev1.Node, taints ...corev1.Taint) *corev1.Node {
		node.Spec.Taints = taints
		return node
	}

	tests := map[string]struct {
		objects []client.Object
		config  string
		// tolerations the DaemonSet has before.
		tolerations     []corev1.Toleration
		wantTerms       []corev1.NodeSelectorTerm
		wantTolerations []corev1.Toleration
	}{
		"no groups": {
			objects:   []client.Object{testNode("worker", "a", corev1.ConditionTrue)},
			wantTerms: []corev1.NodeSelectorTerm{nowhere},
		},
		"each group adds its nodes": {
			objects:   []client.Object{testNodeGroup("b"), testNodeGroup("a")},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a"), inGroup("b")},
		},
		"groups with the same nodes": {
			objects:   []client.Object{groupOf("one", inGroup("a")), groupOf("two", inGroup("a"))},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a")},
		},
		"any term of a group selects its nodes": {
			objects:   []client.Object{groupOf("mixed", name("worker"), label("zone", corev1.NodeSelectorOpNotIn, "x"), inGroup("a"))},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a"), label("zone", corev1.NodeSelectorOpNotIn, "x"), name("worker")},
		},
		"a group without a node affinity has no nodes": {
			objects:   []client.Object{withoutAffinity},
			wantTerms: []corev1.NodeSelectorTerm{nowhere},
		},
		"an invalid term does not hold up the others": {
			objects: []client.Object{testNodeGroup("a"), groupOf("invalid", inGroup("b"), label("zone", "Nonsense", "x"), label("zone", corev1.NodeSelectorOpIn),
				label("not a label", corev1.NodeSelectorOpExists), corev1.NodeSelectorTerm{},
				corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{Key: "metadata.uid", Operator: corev1.NodeSelectorOpIn, Values: []string{"x"}}}},
				name("Node_1"))},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a"), inGroup("b")},
		},
		"the tolerations of the settings and of every group": {
			objects: []client.Object{
				tolerating(testNodeGroup("a"), gpu),
				tolerating(testNodeGroup("b"), gpu, corev1.Toleration{Operator: "Nonsense"}, corev1.Toleration{Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"}),
			},
			config: `{"tolerations":[{"key":"team","value":"ml"}]}`,
			// One that no group has any more.
			tolerations:     []corev1.Toleration{{Key: "old", Operator: corev1.TolerationOpExists}},
			wantTerms:       []corev1.NodeSelectorTerm{inGroup("a"), inGroup("b")},
			wantTolerations: []corev1.Toleration{gpu, team},
		},
		"the agent stays on a node that left its group and holds models": {
			objects: []client.Object{
				testNodeGroup("a"), testNode("stays", "a", corev1.ConditionTrue), testNode("left", "none", corev1.ConditionTrue),
				models("stays", downloaded), models("left", downloaded),
			},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a"), name("left")},
		},
		"it stays with the taints of the group that is gone": {
			objects: []client.Object{
				tainted(testNode("left", "a", corev1.ConditionFalse), corev1.Taint{Key: "gpu", Value: "present", Effect: corev1.TaintEffectNoSchedule}),
				models("left", downloaded),
			},
			tolerations:     []corev1.Toleration{gpu},
			wantTerms:       []corev1.NodeSelectorTerm{name("left")},
			wantTolerations: []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpEqual, Value: "present", Effect: corev1.TaintEffectNoSchedule}},
		},
		"it stays with the taints of the node's next owner": {
			objects: []client.Object{
				tolerating(testNodeGroup("a"), gpu),
				tainted(testNode("left", "none", corev1.ConditionTrue),
					corev1.Taint{Key: "dedicated", Value: "team-b", Effect: corev1.TaintEffectNoSchedule},
					corev1.Taint{Key: "node-role.kubernetes.io/infra", Effect: corev1.TaintEffectNoExecute},
					// It keeps no Pod off.
					corev1.Taint{Key: "busy", Effect: corev1.TaintEffectPreferNoSchedule},
					// These come and go with the state of the node, and each change would restart every agent.
					corev1.Taint{Key: "node.kubernetes.io/unschedulable", Effect: corev1.TaintEffectNoSchedule},
					corev1.Taint{Key: "node.cloudprovider.kubernetes.io/shutdown", Effect: corev1.TaintEffectNoSchedule}),
				models("left", downloaded),
			},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a"), name("left")},
			wantTolerations: []corev1.Toleration{
				{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "team-b", Effect: corev1.TaintEffectNoSchedule},
				gpu,
				{Key: "node-role.kubernetes.io/infra", Operator: corev1.TolerationOpEqual, Effect: corev1.TaintEffectNoExecute},
			},
		},
		"the taints of a node in a group, or without models, are not its business": {
			objects: []client.Object{
				testNodeGroup("a"),
				tainted(testNode("member", "a", corev1.ConditionTrue), corev1.Taint{Key: "dedicated", Value: "team-b", Effect: corev1.TaintEffectNoSchedule}),
				tainted(testNode("empty", "none", corev1.ConditionTrue), corev1.Taint{Key: "dedicated", Value: "team-c", Effect: corev1.TaintEffectNoSchedule}),
				models("member", downloaded), models("empty", v1alpha1.LocalModelNodeStatus{}),
			},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a")},
		},
		"it stays while Pods use a model or a folder it found waits": {
			objects: []client.Object{
				testNode("used", "none", corev1.ConditionTrue), testNode("found", "none", corev1.ConditionTrue), testNode("idle", "none", corev1.ConditionTrue),
				models("used", v1alpha1.LocalModelNodeStatus{ModelUsage: []v1alpha1.ModelUsage{{StorageKey: "key", Pods: 1}}}),
				models("found", v1alpha1.LocalModelNodeStatus{FoundModels: []v1alpha1.FoundModel{{StorageKey: "key"}}}),
				models("idle", v1alpha1.LocalModelNodeStatus{ModelUsage: []v1alpha1.ModelUsage{{StorageKey: "key", UseCount: 1}}}),
			},
			wantTerms: []corev1.NodeSelectorTerm{name("found"), name("used")},
		},
		"it does not go to a node outside the groups where no agent ran": {
			objects:   []client.Object{testNodeGroup("a"), testNode("other", "none", corev1.ConditionTrue), models("other", v1alpha1.LocalModelNodeStatus{})},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a")},
		},
		"a node that left the cluster": {
			objects:   []client.Object{testNodeGroup("a"), models("removed", downloaded)},
			wantTerms: []corev1.NodeSelectorTerm{inGroup("a")},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			preferred := []corev1.PreferredSchedulingTerm{{Weight: 1, Preference: label("kept", corev1.NodeSelectorOpExists)}}
			daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.NodeAgentDaemonSetName}}
			daemonSet.Spec.Template.Spec = corev1.PodSpec{
				NodeSelector: map[string]string{"local.cache.ai/node": "worker"},
				Affinity:     &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{PreferredDuringSchedulingIgnoredDuringExecution: preferred}},
				Tolerations:  tc.tolerations,
			}
			config := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName},
				Data:       map[string]string{"localModel": tc.config},
			}
			if tc.config == "" {
				config.Data = nil
			}
			cl := newLocalModelCacheClient(t, append(slices.Clone(tc.objects), daemonSet, config)...)
			reconciler := &NodeAgentReconciler{Client: cl, Log: logr.Discard()}
			reconcile := func() *appsv1.DaemonSet {
				t.Helper()
				_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(daemonSet)})
				require.NoError(t, err)
				got := &appsv1.DaemonSet{}
				require.NoError(t, cl.Get(t.Context(), client.ObjectKeyFromObject(daemonSet), got))
				return got
			}
			first := reconcile()
			spec := first.Spec.Template.Spec
			require.Empty(t, spec.NodeSelector, "a node selector would narrow the groups")
			require.Equal(t, tc.wantTerms, spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
			require.Equal(t, preferred, spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution)
			require.Equal(t, tc.wantTolerations, spec.Tolerations)
			require.Equal(t, first.ResourceVersion, reconcile().ResourceVersion, "each change of the template restarts every agent")
		})
	}
}

// A distribution may leave out the agent, and the chart may create it after the controller.
func TestNodeAgentReconcilerWithoutADaemonSet(t *testing.T) {
	reconciler := &NodeAgentReconciler{Client: newLocalModelCacheClient(t, testNodeGroup("a")), Log: logr.Discard()}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: constants.SystemNamespace, Name: constants.NodeAgentDaemonSetName}})
	require.NoError(t, err)
}

// The owner of a group learns from its events which of its entries have no effect, for as long as
// they are there.
func TestNodeAgentReconcilerWarnsAboutInvalidEntries(t *testing.T) {
	invalid := testNodeGroup("invalid")
	terms := &invalid.Spec.PersistentVolumeSpec.NodeAffinity.Required.NodeSelectorTerms
	*terms = append(*terms, corev1.NodeSelectorTerm{}, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
		Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"Node_1"},
	}}})
	invalid.Spec.Tolerations = []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}, {Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.NodeAgentDaemonSetName}}
	config := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName},
		Data:       map[string]string{"localModel": `{"tolerations":[{"value":"ml"}]}`},
	}
	recorder := &regardingRecorder{}
	cl := newLocalModelCacheClient(t, daemonSet, config, testNodeGroup("valid"), invalid)
	reconciler := &NodeAgentReconciler{Client: cl, Recorder: recorder, Log: logr.Discard()}
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(daemonSet)}

	result, err := reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter, "the API server deletes events after an hour")
	require.Less(t, result.RequeueAfter, time.Hour)
	require.Len(t, recorder.events, 3, "events with the same object, type, reason and action count as one, with the text of the first")
	for event, parts := range map[string][]string{
		"LocalModelNodeGroup/invalid Warning InvalidNodeAffinity":                       {"nodeSelectorTerms[1]", "nodeSelectorTerms[2]", `"Node_1"`},
		"LocalModelNodeGroup/invalid Warning InvalidTolerations":                        {"tolerations[1]", "Gt"},
		"DaemonSet/" + constants.NodeAgentDaemonSetName + " Warning InvalidTolerations": {"tolerations[0]", "key"},
	} {
		for _, part := range parts {
			require.Contains(t, recorder.events[event], part, event)
		}
	}

	config.Data = nil
	require.NoError(t, cl.Update(t.Context(), config))
	invalid.Spec.Tolerations = nil
	require.NoError(t, cl.Update(t.Context(), invalid))
	recorder.events = nil
	result, err = reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.Len(t, recorder.events, 1)
	require.Contains(t, recorder.events, "LocalModelNodeGroup/invalid Warning InvalidNodeAffinity")

	require.NoError(t, cl.Delete(t.Context(), invalid))
	recorder.events = nil
	result, err = reconciler.Reconcile(t.Context(), request)
	require.NoError(t, err)
	require.Zero(t, result)
	require.Empty(t, recorder.events)
}

// regardingRecorder records the last note of each event by its object, type and reason.
type regardingRecorder struct {
	events map[string]string
}

func (r *regardingRecorder) Eventf(regarding, _ runtime.Object, eventType, reason, _, note string, args ...any) {
	if r.events == nil {
		r.events = map[string]string{}
	}
	kind := strings.TrimPrefix(reflect.TypeOf(regarding).Elem().String(), "v1alpha1.")
	r.events[strings.TrimPrefix(kind, "v1.")+"/"+regarding.(client.Object).GetName()+" "+eventType+" "+reason] = fmt.Sprintf(note, args...)
}
