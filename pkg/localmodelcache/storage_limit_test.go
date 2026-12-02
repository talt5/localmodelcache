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

package localmodelcache

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

var pinLabel = map[string]string{constants.PinnedLabelKey: constants.PinnedLabelValue}

func limitScheme(t *testing.T) *runtime.Scheme {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return scheme
}

func cacheUsage(uri, size string, groups ...string) CacheUsage {
	return CacheUsage{SourceModelUri: uri, StorageKey: v1alpha1.GetStorageKey(uri, nil), ModelSize: resource.MustParse(size), NodeGroups: groups}
}

func pinnedUsage(uri, size string, groups ...string) CacheUsage {
	usage := cacheUsage(uri, size, groups...)
	usage.Pinned = true
	return usage
}

func limitedGroup(name, limit string, policy v1alpha1.EvictionPolicy) *v1alpha1.LocalModelNodeGroup {
	group := nodeGroupAt(name, "/mnt/models")
	group.Spec.StorageLimit = resource.MustParse(limit)
	group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: policy}
	return &group
}

func TestCheckStorageLimit(t *testing.T) {
	// gpu pins a (4Gi), which ns/a caches unpinned at 2Gi, and q (3Gi), and holds b (3Gi) on demand.
	// full pins f (8Gi), more than its 5Gi.
	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(
		limitedGroup("gpu", "10Gi", v1alpha1.EvictionPolicyLeastRecentlyUsed),
		limitedGroup("full", "5Gi", v1alpha1.EvictionPolicyLeastRecentlyUsed),
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", Labels: pinLabel}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-ns-a"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "q", Namespace: "ns", UID: "uid-q", Labels: pinLabel}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://q", ModelSize: resource.MustParse("3Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: "uid-b"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://b", ModelSize: resource.MustParse("3Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns", UID: "uid-s"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://s", ModelSize: resource.MustParse("500Gi"), PVCRef: ptr.To("pvc"),
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "f", Namespace: "ns", UID: "uid-f", Labels: pinLabel}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://f", ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"full"},
		}},
	).Build()

	otherServer := pinnedUsage("hf://a", "4Gi", "gpu")
	otherServer.StorageKey = "another-folder"
	stranded := "LocalModelNodeGroup gpu: its pinned models take 10Gi of its storageLimit 10Gi on every node, so these models no longer fit on any node, " +
		"and the Pods that need them wait: hf://b (3Gi)"
	tests := map[string]struct {
		uid         types.UID
		old         *CacheUsage
		usage       CacheUsage
		wantErr     string
		wantWarning string
	}{
		"a model fits next to the pinned ones, whatever the others take": {usage: cacheUsage("hf://c", "3Gi", "gpu")},
		"a model too large to fit next to the pinned ones": {
			usage:   cacheUsage("hf://c", "3073Mi", "gpu"),
			wantErr: "LocalModelNodeGroup gpu cannot hold hf://c (3073Mi) next to its pinned models, which take 7Gi of its storageLimit 10Gi on every node: hf://a (4Gi), hf://q (3Gi)",
		},
		"a model larger than the limit":                              {usage: cacheUsage("hf://c", "11Gi", "gpu"), wantErr: "cannot hold hf://c (11Gi), which is larger than its storageLimit 10Gi"},
		"pinned models that fit together, and leave a model no room": {usage: pinnedUsage("hf://p", "3Gi", "gpu"), wantWarning: stranded},
		"pinned models that do not fit together": {
			usage:   pinnedUsage("hf://p", "4Gi", "gpu"),
			wantErr: "the pinned models of LocalModelNodeGroup gpu go to every node and would need 11Gi, more than its storageLimit 10Gi: hf://a (4Gi), hf://p (4Gi), hf://q (3Gi)",
		},
		"pinning a cache":                            {uid: "uid-b", old: ptr.To(cacheUsage("hf://b", "3Gi", "gpu")), usage: pinnedUsage("hf://b", "3Gi", "gpu")},
		"a pinned URI counts once":                   {usage: pinnedUsage("hf://a", "4Gi", "gpu")},
		"a pinned URI on another server does not":    {usage: otherServer, wantErr: "would need 11Gi"},
		"the largest size of a pinned URI counts":    {uid: "uid-ns-a", old: ptr.To(cacheUsage("hf://a", "2Gi", "gpu")), usage: cacheUsage("hf://a", "8Gi", "gpu"), wantErr: "would need 11Gi"},
		"a pinned URI grows within the limit":        {uid: "uid-ns-a", old: ptr.To(cacheUsage("hf://a", "2Gi", "gpu")), usage: cacheUsage("hf://a", "7Gi", "gpu"), wantWarning: stranded},
		"growing a model past the room it can get":   {uid: "uid-b", old: ptr.To(cacheUsage("hf://b", "3Gi", "gpu")), usage: cacheUsage("hf://b", "4Gi", "gpu"), wantErr: "cannot hold hf://b (4Gi) next to its pinned models"},
		"every group is checked":                     {usage: cacheUsage("hf://c", "1Gi", "gpu", "full"), wantErr: "LocalModelNodeGroup full cannot hold hf://c (1Gi) next to its pinned models"},
		"an update of a pinned cache over the limit": {uid: "uid-f", old: ptr.To(pinnedUsage("hf://f", "8Gi", "full")), usage: pinnedUsage("hf://f", "8Gi", "full")},
		"shrinking a pinned cache over the limit":    {uid: "uid-f", old: ptr.To(pinnedUsage("hf://f", "8Gi", "full")), usage: pinnedUsage("hf://f", "6Gi", "full")},
		"unpinning a cache over the limit":           {uid: "uid-f", old: ptr.To(pinnedUsage("hf://f", "8Gi", "full")), usage: cacheUsage("hf://f", "8Gi", "full")},
		"adding a group that has no room":            {uid: "uid-b", old: ptr.To(cacheUsage("hf://b", "3Gi", "gpu")), usage: cacheUsage("hf://b", "3Gi", "gpu", "full"), wantErr: "LocalModelNodeGroup full"},
		"a missing group is left to others":          {usage: pinnedUsage("hf://c", "900Gi", "nope")},
		"a shared PVC claims nothing":                {usage: pinnedUsage("hf://c", "900Gi")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			warnings, err := CheckStorageLimit(t.Context(), reader, reader, tc.uid, tc.old, tc.usage)
			if tc.wantWarning != "" {
				require.Equal(t, []string{tc.wantWarning}, warnings)
			} else {
				require.Empty(t, warnings, "no node holds anything")
			}
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCheckStorageLimitCountsNegativeSizesAsZero(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(
		limitedGroup("gpu", "10Gi", v1alpha1.EvictionPolicyLeastRecentlyUsed),
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "uid-n", Labels: pinLabel}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://n", ModelSize: resource.MustParse("-100Gi"), NodeGroups: []string{"gpu"},
		}},
	).Build()
	_, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, pinnedUsage("hf://c", "10Gi", "gpu"))
	require.NoError(t, err)
	_, err = CheckStorageLimit(t.Context(), reader, reader, "", nil, cacheUsage("hf://c", "10241Mi", "gpu"))
	require.ErrorContains(t, err, "larger than its storageLimit", "a negative modelSize must not make room for other models")
}

// TestCheckStorageLimitOnTheNodes pins a model in a group whose nodes hold other models.
func TestCheckStorageLimitOnTheNodes(t *testing.T) {
	now := metav1.Now()
	node := func(name, group string) *corev1.Node {
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"group": group}}}
	}
	holding := func(name string, observed bool, models ...v1alpha1.ModelUsage) *v1alpha1.LocalModelNode {
		localModelNode := &v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
		for _, model := range models {
			uri := "hf://" + model.StorageKey
			localModelNode.Spec.LocalModels = append(localModelNode.Spec.LocalModels,
				v1alpha1.LocalModelInfo{SourceModelUri: uri, ModelName: model.StorageKey, NodeGroup: "gpu"})
			model.StorageKey = v1alpha1.GetStorageKey(uri, nil)
			localModelNode.Status.ModelUsage = append(localModelNode.Status.ModelUsage, model)
		}
		if observed {
			localModelNode.Status.UsageObservedTime = &now
		}
		return localModelNode
	}
	cache := func(name, size string) *v1alpha1.LocalModelCache {
		return &v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: name, UID: types.UID("uid-" + name)}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://" + name, ModelSize: resource.MustParse(size), NodeGroups: []string{"gpu"},
		}}
	}
	objects := func(policy v1alpha1.EvictionPolicy) []client.Object {
		return []client.Object{
			limitedGroup("gpu", "10Gi", policy),
			cache("x", "4Gi"), cache("y", "4Gi"), cache("z", "4Gi"), cache("p", "8Gi"),
			node("evicts", "gpu"), holding("evicts", true, v1alpha1.ModelUsage{StorageKey: "x"}),
			node("in-use", "gpu"), holding("in-use", true, v1alpha1.ModelUsage{StorageKey: "y", Pods: 1}),
			node("not-reporting", "gpu"), holding("not-reporting", false, v1alpha1.ModelUsage{StorageKey: "z"}),
			node("empty", "gpu"),
			node("other-group", "cpu"), holding("other-group", true, v1alpha1.ModelUsage{StorageKey: "y", Pods: 1}),
		}
	}

	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(objects(v1alpha1.EvictionPolicyLeastRecentlyUsed)...).Build()
	pin := pinnedUsage("hf://p", "8Gi", "gpu")
	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "uid-p", ptr.To(cacheUsage("hf://p", "8Gi", "gpu")), pin)
	require.NoError(t, err)
	require.Equal(t, []string{
		"LocalModelNodeGroup gpu: its pinned models take 8Gi of its storageLimit 10Gi on every node, so these models no longer fit on any node, " +
			"and the Pods that need them wait: hf://x (4Gi), hf://y (4Gi), hf://z (4Gi)",
		"LocalModelNodeGroup gpu: the pinned model hf://p evicts idle models to make room on node evicts " +
			"(policy LeastRecentlyUsed), and waits for room on nodes in-use, not-reporting, where Pods use or caches pin the other models",
	}, warnings)

	warnings, err = CheckStorageLimit(t.Context(), reader, reader, "uid-p", ptr.To(pin), pin)
	require.NoError(t, err)
	require.Empty(t, warnings, "a pinned cache that does not grow is not planned again")

	none := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(objects(v1alpha1.EvictionPolicyNone)...).Build()
	_, err = CheckStorageLimit(t.Context(), none, none, "uid-p", ptr.To(cacheUsage("hf://p", "8Gi", "gpu")), pin)
	require.EqualError(t, err, "LocalModelNodeGroup gpu has no room for the pinned model hf://p (8Gi) on nodes evicts, in-use, "+
		"not-reporting, and its eviction policy is None")
}

func TestCheckStorageLimitIgnoresCachesBeingDeleted(t *testing.T) {
	created, deleted := metav1.NewTime(evictionEpoch), metav1.NewTime(evictionEpoch.Add(time.Hour))
	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(
		limitedGroup("gpu", "10Gi", v1alpha1.EvictionPolicyLeastRecentlyUsed),
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", CreationTimestamp: created, Labels: pinLabel}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelCache{
			ObjectMeta: metav1.ObjectMeta{
				Name: "d", UID: "uid-d", CreationTimestamp: created, DeletionTimestamp: &deleted, Finalizers: []string{"foregroundDeletion"}, Labels: pinLabel,
			},
			Spec: v1alpha1.LocalModelCacheSpec{SourceModelUri: "hf://d", ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"gpu"}},
		},
	).Build()
	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, pinnedUsage("hf://e", "4Gi", "gpu"))
	require.NoError(t, err, "a and e fit in 10Gi")
	require.Empty(t, warnings)
}

// A pin that leaves another model no room on any node is accepted with a warning that names it.
func TestCheckStorageLimitWarnsAboutModelsThatNoLongerFit(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(
		limitedGroup("gpu", "10Gi", v1alpha1.EvictionPolicyLeastRecentlyUsed),
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "small", UID: "uid-small"}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://small", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "large", UID: "uid-large"}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://large", ModelSize: resource.MustParse("5Gi"), NodeGroups: []string{"gpu"},
		}},
	).Build()

	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, pinnedUsage("hf://p", "4Gi", "gpu"))
	require.NoError(t, err)
	require.Empty(t, warnings, "both models still fit next to a 4Gi pinned model")

	warnings, err = CheckStorageLimit(t.Context(), reader, reader, "", nil, pinnedUsage("hf://p", "6Gi", "gpu"))
	require.NoError(t, err)
	require.Equal(t, []string{"LocalModelNodeGroup gpu: its pinned models take 6Gi of its storageLimit 10Gi on every node, " +
		"so these models no longer fit on any node, and the Pods that need them wait: hf://large (5Gi)"}, warnings)

	warnings, err = CheckStorageLimit(t.Context(), reader, reader, "uid-small", ptr.To(cacheUsage("hf://small", "2Gi", "gpu")), pinnedUsage("hf://small", "2Gi", "gpu"))
	require.NoError(t, err)
	require.Empty(t, warnings, "pinning a model leaves 8Gi next to it, which the 5Gi model fits in")
}

// On a node in two groups, a cache counts in the first of its groups that the node is in, as the
// controller counts it, so a pin in one group is planned without the models of the other.
func TestCheckStorageLimitCountsEachCacheInItsFirstGroup(t *testing.T) {
	now := metav1.Now()
	first := limitedGroup("first", "4Gi", v1alpha1.EvictionPolicyNone)
	second := limitedGroup("second", "4Gi", v1alpha1.EvictionPolicyNone)
	// One node in both groups.
	second.Spec.PersistentVolumeSpec.NodeAffinity = first.Spec.PersistentVolumeSpec.NodeAffinity
	reader := fake.NewClientBuilder().WithScheme(limitScheme(t)).WithObjects(first, second,
		&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "shared", Labels: map[string]string{"group": "first"}}},
		&v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: "shared"},
			Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
				{ModelName: "elsewhere", SourceModelUri: "hf://elsewhere", NodeGroup: "first"},
			}},
			Status: v1alpha1.LocalModelNodeStatus{UsageObservedTime: &now},
		},
		// On the shared node it counts in the first group.
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "elsewhere", UID: "uid-elsewhere"}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://elsewhere", ModelSize: resource.MustParse("3Gi"), NodeGroups: []string{"first", "second"},
		}},
	).Build()
	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, pinnedUsage("hf://p", "2Gi", "second"))
	require.NoError(t, err, "on the shared node, the second group holds nothing but p, so p does not wait there")
	require.Equal(t, []string{"LocalModelNodeGroup second: its pinned models take 2Gi of its storageLimit 4Gi on every node, " +
		"so these models no longer fit on any node, and the Pods that need them wait: hf://elsewhere (3Gi)"}, warnings)
}
