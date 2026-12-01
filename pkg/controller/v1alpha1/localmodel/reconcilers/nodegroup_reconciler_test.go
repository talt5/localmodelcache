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
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

// sizedCache is a cache of hf://org/<name> with a modelSize.
func sizedCache(name, size string, groups ...string) *v1alpha1.LocalModelCache {
	cache := testCache(name, groups...)
	cache.Spec.ModelSize = resource.MustParse(size)
	return cache
}

// holding is the LocalModelNode of a node that lists these caches of hf://org/<name> for a group.
func holding(node, group string, names ...string) *v1alpha1.LocalModelNode {
	localModelNode := &v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: node}}
	for _, name := range names {
		localModelNode.Spec.LocalModels = append(localModelNode.Spec.LocalModels,
			v1alpha1.LocalModelInfo{ModelName: name, SourceModelUri: "hf://org/" + name, NodeGroup: group})
	}
	return localModelNode
}

// reconcileGroup reconciles the node group "a" and returns it.
func reconcileGroup(t *testing.T, cl client.Client) *v1alpha1.LocalModelNodeGroup {
	t.Helper()
	reconciler := &NodeGroupReconciler{Client: cl, Log: logr.Discard()}
	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "a"}})
	require.NoError(t, err)
	require.Zero(t, result)
	group := &v1alpha1.LocalModelNodeGroup{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "a"}, group))
	return group
}

func TestNodeGroupReconcilerWritesTheUsedSpace(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("10Gi")
	shared := sizedCache("one", "2Gi", "a")
	shared.Name = "shared"
	cl := newLocalModelCacheClient(t, group, sizedCache("one", "4Gi", "a"), shared, sizedCache("two", "3Gi", "a", "b"),
		sizedCache("elsewhere", "50Gi", "b"),
		testNode("full", "a", corev1.ConditionTrue), holding("full", "a", "one", "shared", "two", "gone"),
		testNode("half", "a", corev1.ConditionFalse), holding("half", "a", "two"),
		testNode("empty", "a", corev1.ConditionTrue),
		testNode("other", "b", corev1.ConditionTrue), holding("other", "b", "elsewhere"),
		holding("removed", "a", "one"))

	group = reconcileGroup(t, cl)
	require.Equal(t, []v1alpha1.NodeGroupNode{
		{Name: "empty", Used: resource.MustParse("0")},
		{Name: "full", Used: resource.MustParse("7Gi")},
		{Name: "half", Used: resource.MustParse("3Gi")},
	}, normalized(group.Status.Nodes), "caches with the same source count once, and a deleted cache's model counts as zero")
	require.Equal(t, "7Gi", group.Status.Used.String(), "used is the fullest node")
	require.Equal(t, "3Gi", group.Status.Available.String())

	group.Spec.StorageLimit = resource.MustParse("5Gi")
	require.NoError(t, cl.Update(t.Context(), group))
	group = reconcileGroup(t, cl)
	require.Equal(t, "0", group.Status.Available.String(), "a group with a node over its limit has nothing available")
}

// normalized formats the quantities as the API returns them, for comparisons.
func normalized(nodes []v1alpha1.NodeGroupNode) []v1alpha1.NodeGroupNode {
	out := make([]v1alpha1.NodeGroupNode, 0, len(nodes))
	for _, node := range nodes {
		out = append(out, v1alpha1.NodeGroupNode{Name: node.Name, Used: resource.MustParse(node.Used.String())})
	}
	return out
}

func TestNodeGroupsListedByALocalModelNode(t *testing.T) {
	localModelNode := holding("worker", "a", "one", "two")
	localModelNode.Spec.LocalModels = append(localModelNode.Spec.LocalModels, v1alpha1.LocalModelInfo{ModelName: "old"}, v1alpha1.LocalModelInfo{ModelName: "b", NodeGroup: "b"})
	require.Equal(t, []ctrl.Request{
		{NamespacedName: types.NamespacedName{Name: "a"}}, {NamespacedName: types.NamespacedName{Name: "b"}},
	}, nodeGroupsListed(t.Context(), localModelNode))
}

func TestNodeGroupsOfACache(t *testing.T) {
	cache := testCache("one", "a", "b", "a")
	require.ElementsMatch(t, []ctrl.Request{
		{NamespacedName: types.NamespacedName{Name: "a"}}, {NamespacedName: types.NamespacedName{Name: "b"}},
	}, nodeGroupsOf(t.Context(), cache))
	namespaced := &v1alpha1.LocalModelNamespaceCache{Spec: v1alpha1.LocalModelNamespaceCacheSpec{NodeGroups: []string{"c"}}}
	require.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Name: "c"}}}, nodeGroupsOf(t.Context(), namespaced))
}
