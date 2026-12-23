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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

func kernelCacheConfigMap(enabled bool) *corev1.ConfigMap {
	value := `{"enabled":false}`
	if enabled {
		value = `{"enabled":true}`
	}
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      constants.LocalModelConfigMapName,
			Namespace: constants.SystemNamespace,
		},
		Data: map[string]string{"kernelcache": value},
	}
}

func newKernelCacheClient(scheme *runtime.Scheme, enabled bool, objects ...client.Object) client.Client {
	objects = append(objects, kernelCacheConfigMap(enabled))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
}

func TestKernelCacheNodeReconcilerCleansUpWhenDisabled(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec: v1alpha1.KernelCacheNodeGroupSpec{
			NodeSelector: map[string]string{"role": "gpu"},
			Tolerations:  []corev1.Toleration{{Key: "gpu", Operator: corev1.TolerationOpExists}},
		},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{"role": "gpu"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, group, node, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}
	reconcile := func() {
		t.Helper()
		_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: group.Name}})
		require.NoError(t, err)
	}
	agent := func() corev1.PodSpec {
		t.Helper()
		current := &appsv1.DaemonSet{}
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(daemonSet), current))
		return current.Spec.Template.Spec
	}
	reconcile()
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: node.Name}, &v1alpha1.KernelCacheNode{}))
	require.NotEmpty(t, agent().Tolerations)

	// The chart sets the node selector while the kernel cache is disabled.
	current := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(daemonSet), current))
	selector := map[string]string{kernelCacheNodeAgentDisabledKey: kernelCacheNodeAgentDisabledValue}
	current.Spec.Template.Spec.NodeSelector = selector
	require.NoError(t, k8sClient.Update(t.Context(), current))
	require.NoError(t, k8sClient.Update(t.Context(), kernelCacheConfigMap(false)))
	reconcile()

	require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKey{Name: node.Name}, &v1alpha1.KernelCacheNode{})))
	require.Equal(t, selector, agent().NodeSelector)
	require.Empty(t, agent().Tolerations)
	require.Equal(t, []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: kernelCacheNodeAgentDisabledKey, Operator: corev1.NodeSelectorOpIn, Values: []string{kernelCacheNodeAgentDisabledValue},
		}},
	}}, agent().Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
}

// An install that never uses the kernel cache may leave out its agent.
func TestKernelCacheNodeReconcilerDisabledWithoutAnAgent(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	reconciler := &KernelCacheNodeReconciler{Client: newKernelCacheClient(scheme, false)}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "any"}})
	require.NoError(t, err)

	reconciler = &KernelCacheNodeReconciler{Client: newKernelCacheClient(scheme, true)}
	_, err = reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "any"}})
	require.Error(t, err, "an enabled kernel cache needs its agent")
}

// Delete KCN objects whose nodes no longer match any node group.
func TestKernelCacheNodeReconcilerRemovesOrphanNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{"role": "gpu"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	orphan := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "orphan-node"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, group, node, orphan, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)})
	require.NoError(t, err)

	require.Error(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(orphan), &v1alpha1.KernelCacheNode{}))
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Name: node.Name}, &v1alpha1.KernelCacheNode{}))
}

// Keep KCN objects when their nodes temporarily become not ready.
func TestKernelCacheNodeReconcilerKeepsNotReadyMatchingNode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{"role": "gpu"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}},
	}
	kernelCacheNode := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: node.Name}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, group, node, kernelCacheNode, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(kernelCacheNode), &v1alpha1.KernelCacheNode{}))
}

func TestKernelCacheNodeReconcilerCreatesNotReadyMatchingNode(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{"role": "gpu"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionFalse}}},
	}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, group, node, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKey{Name: node.Name}, &v1alpha1.KernelCacheNode{}))
}

// One group with entries that the API server refuses must not keep the agent off the other groups.
func TestKernelCacheNodeReconcilerLeavesOutInvalidEntries(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	group := func(name string, selector map[string]string, tolerations ...corev1.Toleration) *v1alpha1.KernelCacheNodeGroup {
		return &v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: selector, Tolerations: tolerations}}
	}
	gpu := corev1.Toleration{Key: "gpu", Operator: corev1.TolerationOpExists}
	team := corev1.Toleration{Key: "team", Value: "ml"}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", Labels: map[string]string{"pool": "good"}}}
	other := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "other", Labels: map[string]string{"pool": "other"}}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, node, other, daemonSet,
		group("empty", nil, team),
		group("good", map[string]string{"pool": "good"}, gpu),
		group("labels", map[string]string{"a b": "x", "pool": "not valid!"}, team),
		group("slots", map[string]string{"pool": "slots"}, corev1.Toleration{Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"}, gpu, corev1.Toleration{Key: "x", Operator: "In"}),
	)
	recorder := &groupRecorder{}
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient, Recorder: recorder}
	reconcile := func() ctrl.Result {
		t.Helper()
		result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "any"}})
		require.NoError(t, err)
		return result
	}
	require.Equal(t, 30*time.Minute, reconcile().RequeueAfter, "the events expire after an hour")

	updated := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(daemonSet), updated))
	pool := func(name string) corev1.NodeSelectorTerm {
		return corev1.NodeSelectorTerm{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{name}}}}
	}
	require.Equal(t, []corev1.NodeSelectorTerm{pool("good"), pool("slots")}, updated.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
	require.Equal(t, []corev1.Toleration{gpu}, updated.Spec.Template.Spec.Tolerations)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: "worker"}, &v1alpha1.KernelCacheNode{}))
	require.True(t, apierrors.IsNotFound(k8sClient.Get(t.Context(), client.ObjectKey{Name: "other"}, &v1alpha1.KernelCacheNode{})), "a group without a selector selects no node")

	require.Len(t, recorder.events, 3)
	for event, parts := range map[string][]string{
		"empty Warning InvalidNodeSelector":  {"The kernel cache agent is placed without what is not valid: ", "nodeSelector is empty"},
		"labels Warning InvalidNodeSelector": {`invalid key "a b"`, `invalid value "not valid!" of "pool"`},
		"slots Warning InvalidTolerations":   {`tolerations[0]: unsupported operator "Gt"`, `tolerations[2]: unsupported operator "In"`},
	} {
		for _, part := range parts {
			require.Contains(t, recorder.events[event], part, event)
		}
	}

	for _, name := range []string{"empty", "labels"} {
		require.NoError(t, k8sClient.Delete(t.Context(), group(name, nil)))
	}
	require.Equal(t, 30*time.Minute, reconcile().RequeueAfter, "a toleration is enough")
	require.NoError(t, k8sClient.Delete(t.Context(), group("slots", nil)))
	recorder.events = nil
	require.Zero(t, reconcile())
	require.Empty(t, recorder.events)
}

// groupRecorder records the note of each event by its object, type and reason.
type groupRecorder struct {
	events map[string]string
}

func (r *groupRecorder) Eventf(regarding, _ runtime.Object, eventType, reason, _, note string, args ...any) {
	if r.events == nil {
		r.events = map[string]string{}
	}
	r.events[regarding.(client.Object).GetName()+" "+eventType+" "+reason] = fmt.Sprintf(note, args...)
}

func TestKernelCacheNodeReconcilerEnqueuesSingleGlobalRequestForNodeEvent(t *testing.T) {
	reconciler := &KernelCacheNodeReconciler{}

	requests := reconciler.nodeToNodeGroupRequests(context.Background(), &corev1.Node{})

	require.Equal(t, []reconcile.Request{{
		NamespacedName: client.ObjectKey{Name: kernelCacheNodeReconcileRequestName},
	}}, requests)
}

// Nothing else makes the controller look at a KernelCacheNode that somebody deleted, and its node has no
// kernel cache without it. The agents update the status all the time.
func TestKernelCacheNodeReconcilerSeesDeletedNodes(t *testing.T) {
	node := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node-1"}}
	deleted := kernelCacheNodeDeletedPredicate()
	require.True(t, deleted.Delete(event.DeleteEvent{Object: node}))
	require.False(t, deleted.Create(event.CreateEvent{Object: node}))
	require.False(t, deleted.Update(event.UpdateEvent{ObjectOld: node, ObjectNew: node}))
	require.False(t, deleted.Generic(event.GenericEvent{Object: node}))
}

func TestKernelCacheNodeReconcilerConfigMapPredicate(t *testing.T) {
	reconciler := &KernelCacheNodeReconciler{}
	predicate := reconciler.localModelConfigMapPredicate()

	matching := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      constants.LocalModelConfigMapName,
		Namespace: constants.SystemNamespace,
	}}
	if !predicate.Create(event.CreateEvent{Object: matching}) {
		t.Fatal("expected the local model ConfigMap to enqueue the controller")
	}
	if predicate.Create(event.CreateEvent{Object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      constants.LocalModelConfigMapName,
		Namespace: "other",
	}}}) {
		t.Fatal("did not expect a ConfigMap from another namespace to enqueue the controller")
	}
	if predicate.Create(event.CreateEvent{Object: &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name:      "other",
		Namespace: constants.SystemNamespace,
	}}}) {
		t.Fatal("did not expect another ConfigMap to enqueue the controller")
	}
}

// Delete KCN objects when their node group has been removed.
func TestKernelCacheNodeReconcilerRemovesNodesAfterGroupDeletion(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	orphan := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "orphan-node"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := newKernelCacheClient(scheme, true, orphan, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "deleted-group"}})
	require.NoError(t, err)
	require.Error(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(orphan), &v1alpha1.KernelCacheNode{}))
}

// Keep all KCN objects when the node list cannot be read safely.
func TestKernelCacheNodeReconcilerDoesNotDeleteOnNodeListFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	orphan := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "orphan-node"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	baseClient := newKernelCacheClient(scheme, true, group, orphan, daemonSet)
	k8sClient := &failingListClient{Client: baseClient, fail: func(list client.ObjectList) bool {
		_, ok := list.(*corev1.NodeList)
		return ok
	}}
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)})
	require.EqualError(t, err, "node list failed")
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(orphan), &v1alpha1.KernelCacheNode{}))
}

// Keep all KCN objects when the node group list cannot be read safely.
func TestKernelCacheNodeReconcilerDoesNotDeleteOnNodeGroupListFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	orphan := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "orphan-node"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	baseClient := newKernelCacheClient(scheme, true, orphan, daemonSet)
	k8sClient := &failingListClient{Client: baseClient, fail: func(list client.ObjectList) bool {
		_, ok := list.(*v1alpha1.KernelCacheNodeGroupList)
		return ok
	}}
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: "deleted-group"}})
	require.EqualError(t, err, "kernel cache node group list failed")
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(orphan), &v1alpha1.KernelCacheNode{}))
}

// Keep all KCN objects when the KCN list cannot be read safely.
func TestKernelCacheNodeReconcilerDoesNotDeleteOnKernelCacheNodeListFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	group := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec:       v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"role": "gpu"}},
	}
	node := &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu-node", Labels: map[string]string{"role": "gpu"}},
		Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
	}
	orphan := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "orphan-node"}}
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	baseClient := newKernelCacheClient(scheme, true, group, node, orphan, daemonSet)
	k8sClient := &failingListClient{Client: baseClient, fail: func(list client.ObjectList) bool {
		_, ok := list.(*v1alpha1.KernelCacheNodeList)
		return ok
	}}
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(group)})
	require.EqualError(t, err, "kernel cache node list failed")
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(orphan), &v1alpha1.KernelCacheNode{}))
}

type failingListClient struct {
	client.Client
	fail func(client.ObjectList) bool
}

func (c *failingListClient) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if c.fail(list) {
		switch list.(type) {
		case *corev1.NodeList:
			return errors.New("node list failed")
		case *v1alpha1.KernelCacheNodeGroupList:
			return errors.New("kernel cache node group list failed")
		default:
			return errors.New("kernel cache node list failed")
		}
	}
	return c.Client.List(ctx, list, opts...)
}

func TestKernelCacheNodeReconcilerConfiguresAgentDaemonSetFromNodeGroups(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	h100 := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "h100"},
		Spec: v1alpha1.KernelCacheNodeGroupSpec{
			NodeSelector: map[string]string{"nvidia.com/gpu.product": "NVIDIA-H100"},
			Tolerations:  []corev1.Toleration{{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}},
		},
	}
	l40s := &v1alpha1.KernelCacheNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "l40s"},
		Spec: v1alpha1.KernelCacheNodeGroupSpec{
			NodeSelector: map[string]string{"nvidia.com/gpu.product": "NVIDIA-L40S"},
			Tolerations:  []corev1.Toleration{{Key: "workload", Operator: corev1.TolerationOpEqual, Value: "gpu", Effect: corev1.TaintEffectNoSchedule}},
		},
	}
	daemonSet := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName},
		Spec: appsv1.DaemonSetSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			NodeSelector: map[string]string{"local.cache.ai/node": "worker"},
		}}},
	}

	k8sClient := newKernelCacheClient(scheme, true, h100, l40s, daemonSet)
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}
	_, err := reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: h100.Name}})
	require.NoError(t, err)

	updated := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(daemonSet), updated))
	require.Nil(t, updated.Spec.Template.Spec.NodeSelector)
	terms := updated.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.ElementsMatch(t, []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "nvidia.com/gpu.product", Operator: corev1.NodeSelectorOpIn, Values: []string{"NVIDIA-H100"}}}},
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "nvidia.com/gpu.product", Operator: corev1.NodeSelectorOpIn, Values: []string{"NVIDIA-L40S"}}}},
	}, terms)
	require.ElementsMatch(t, append(h100.Spec.Tolerations, l40s.Spec.Tolerations...), updated.Spec.Template.Spec.Tolerations)

	require.NoError(t, k8sClient.Delete(context.Background(), l40s))
	_, err = reconciler.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKey{Name: l40s.Name}})
	require.NoError(t, err)
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(daemonSet), updated))
	require.Equal(t, []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: "nvidia.com/gpu.product", Operator: corev1.NodeSelectorOpIn, Values: []string{"NVIDIA-H100"},
		}},
	}}, updated.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms)
	require.Equal(t, h100.Spec.Tolerations, updated.Spec.Template.Spec.Tolerations)
}

func TestAgentDaemonSetDoesNotScheduleWithoutNodeGroups(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	daemonSet := &appsv1.DaemonSet{ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(daemonSet).Build()
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient}

	require.NoError(t, reconciler.reconcileAgentDaemonSet(context.Background(), nil))
	updated := &appsv1.DaemonSet{}
	require.NoError(t, k8sClient.Get(context.Background(), client.ObjectKeyFromObject(daemonSet), updated))
	terms := updated.Spec.Template.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	require.Equal(t, []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{
			Key: kernelCacheNodeAgentDisabledKey, Operator: corev1.NodeSelectorOpIn, Values: []string{kernelCacheNodeAgentDisabledValue},
		}},
	}}, terms)
}
