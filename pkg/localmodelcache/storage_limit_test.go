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
)

func TestCheckStorageLimit(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	usage := func(uri, size string, groups ...string) CacheUsage {
		return CacheUsage{SourceModelUri: uri, StorageKey: v1alpha1.GetStorageKey(uri, nil), ModelSize: resource.MustParse(size), NodeGroups: groups}
	}
	// gpu holds a (4Gi, cached twice) and b (3Gi) of 10Gi. full already exceeds its 5Gi.
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha1.LocalModelNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.LocalModelNodeGroupSpec{StorageLimit: resource.MustParse("10Gi")}},
		&v1alpha1.LocalModelNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "full"}, Spec: v1alpha1.LocalModelNodeGroupSpec{StorageLimit: resource.MustParse("5Gi")}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a"}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-ns-a"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: "uid-b"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://b", ModelSize: resource.MustParse("3Gi"), NodeGroups: []string{"gpu"},
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "ns", UID: "uid-s"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://s", ModelSize: resource.MustParse("500Gi"), PVCRef: ptr.To("pvc"),
		}},
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "f", Namespace: "ns", UID: "uid-f"}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://f", ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"full"},
		}},
	).Build()

	negative := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha1.LocalModelNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "gpu"}, Spec: v1alpha1.LocalModelNodeGroupSpec{StorageLimit: resource.MustParse("10Gi")}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "n", UID: "uid-n"}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://n", ModelSize: resource.MustParse("-100Gi"), NodeGroups: []string{"gpu"},
		}},
	).Build()
	_, err := CheckStorageLimit(t.Context(), negative, negative, "", nil, usage("hf://c", "11Gi", "gpu"))
	require.ErrorContains(t, err, "in use: 0", "a negative modelSize must not make room for other models")

	otherServer := usage("hf://a", "4Gi", "gpu")
	otherServer.StorageKey = "another-folder"
	tests := map[string]struct {
		uid     types.UID
		old     *CacheUsage
		usage   CacheUsage
		wantErr string
	}{
		"fits exactly":                         {usage: usage("hf://c", "3Gi", "gpu")},
		"too large":                            {usage: usage("hf://c", "3073Mi", "gpu"), wantErr: "storageLimit 10Gi (in use: 7Gi)"},
		"same URI counts once":                 {usage: usage("hf://a", "4Gi", "gpu")},
		"same URI on another server does not":  {usage: otherServer, wantErr: "needs 11Gi"},
		"same URI with a larger size":          {usage: usage("hf://a", "8Gi", "gpu"), wantErr: "needs 11Gi"},
		"every group is checked":               {usage: usage("hf://c", "1Gi", "gpu", "full"), wantErr: "LocalModelNodeGroup full"},
		"same URI in a full group":             {usage: usage("hf://f", "8Gi", "full")},
		"new URI in a full group":              {usage: usage("hf://g", "1Mi", "full"), wantErr: "LocalModelNodeGroup full"},
		"missing group is left to others":      {usage: usage("hf://c", "900Gi", "nope")},
		"shared PVC claims nothing":            {usage: usage("hf://c", "900Gi")},
		"update of an over-limit cache":        {uid: "uid-f", old: ptr.To(usage("hf://f", "8Gi", "full")), usage: usage("hf://f", "8Gi", "full")},
		"shrinking an over-limit cache":        {uid: "uid-f", old: ptr.To(usage("hf://f", "8Gi", "full")), usage: usage("hf://f", "6Gi", "full")},
		"growing within the limit":             {uid: "uid-b", old: ptr.To(usage("hf://b", "3Gi", "gpu")), usage: usage("hf://b", "6Gi", "gpu")},
		"growing past the limit":               {uid: "uid-b", old: ptr.To(usage("hf://b", "3Gi", "gpu")), usage: usage("hf://b", "7Gi", "gpu"), wantErr: "needs 11Gi"},
		"adding a group that has no room":      {uid: "uid-b", old: ptr.To(usage("hf://b", "3Gi", "gpu")), usage: usage("hf://b", "3Gi", "gpu", "full"), wantErr: "LocalModelNodeGroup full"},
		"a smaller copy of a shared URI grows": {uid: "uid-ns-a", old: ptr.To(usage("hf://a", "2Gi", "gpu")), usage: usage("hf://a", "4Gi", "gpu")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			warnings, err := CheckStorageLimit(t.Context(), reader, reader, tc.uid, tc.old, tc.usage)
			require.Empty(t, warnings)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCheckStorageLimitWithEviction(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	key := func(uri string) string { return v1alpha1.GetStorageKey(uri, nil) }
	created := metav1.NewTime(evictionEpoch)

	// lru holds a (Idle) and b (in use) in 10Gi, and evicted e.
	build := func(policy v1alpha1.EvictionPolicy, pinA bool) client.Reader {
		group := nodeGroupAt("lru", "/mnt/models")
		group.Spec.StorageLimit = resource.MustParse("10Gi")
		group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: policy}
		group.Status.Models = []v1alpha1.NodeGroupModel{
			modelState(key("hf://a"), "4Gi", v1alpha1.NodeGroupModelIdle, lastUsed(1)),
			modelState(key("hf://b"), "4Gi", v1alpha1.NodeGroupModelInUse),
			modelState(key("hf://e"), "2Gi", v1alpha1.NodeGroupModelEvicted, evictedAt(5)),
		}
		a := &v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"lru"},
		}}
		if pinA {
			a.Labels = map[string]string{"local.cache.ai/pinned": "true"}
		}
		return fake.NewClientBuilder().WithScheme(scheme).WithObjects(&group, a,
			&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "b", Namespace: "ns", UID: "uid-b", CreationTimestamp: created}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
				SourceModelUri: "hf://b", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"lru"},
			}},
			&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "e", UID: "uid-e", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
				SourceModelUri: "hf://e", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"lru"},
			}},
			volumeAt("b-lru-ns", "/mnt/models/models/"+key("hf://b"), affinityOf("lru"), "ns", "b-lru"),
			podMounting("ns", "vllm", "b-lru", corev1.PodRunning),
		).Build()
	}
	usage := func(name, uri, size string) CacheUsage {
		return CacheUsage{Cache: types.NamespacedName{Name: name}, SourceModelUri: uri, StorageKey: key(uri), ModelSize: resource.MustParse(size), NodeGroups: []string{"lru"}}
	}
	stored := func(name, uri, size, uid string) (types.UID, *CacheUsage) {
		old := usage(name, uri, size)
		old.Created = created
		return types.UID(uid), &old
	}

	tests := map[string]struct {
		policy      v1alpha1.EvictionPolicy
		pinA        bool
		uid         types.UID
		old         *CacheUsage
		usage       CacheUsage
		wantWarning string
		wantErr     string
	}{
		"a model that fits evicts nothing":            {usage: usage("c", "hf://c", "2Gi")},
		"room is made by evicting an idle model":      {usage: usage("c", "hf://c", "4Gi"), wantWarning: "LocalModelNodeGroup lru evicts hf://a (4Gi) to make room (policy LeastRecentlyUsed)"},
		"models in use are never evicted":             {usage: usage("c", "hf://c", "7Gi"), wantErr: "In use or pinned: hf://b (4Gi)"},
		"pinned models are never evicted":             {pinA: true, usage: usage("c", "hf://c", "4Gi"), wantErr: "In use or pinned: hf://a (4Gi), hf://b (4Gi)"},
		"a new cache of an evicted model asks for it": {usage: usage("e2", "hf://e", "4Gi"), wantWarning: "evicts hf://a (4Gi)"},
		"an evicted model can be updated":             {uid: "uid-e", old: func() *CacheUsage { _, old := stored("e", "hf://e", "2Gi", "uid-e"); return old }(), usage: usage("e", "hf://e", "9Gi")},
		"a model can grow into the room it has":       {uid: "uid-a", old: func() *CacheUsage { _, old := stored("a", "hf://a", "4Gi", "uid-a"); return old }(), usage: usage("a", "hf://a", "6Gi")},
		"a model cannot grow past the models in use":  {uid: "uid-a", old: func() *CacheUsage { _, old := stored("a", "hf://a", "4Gi", "uid-a"); return old }(), usage: usage("a", "hf://a", "7Gi"), wantErr: "no room for hf://a (7Gi) within its storageLimit 10Gi"},
		"policy None refuses as before":               {policy: v1alpha1.EvictionPolicyNone, usage: usage("c", "hf://c", "4Gi"), wantErr: "exceeds its storageLimit 10Gi"},
		"a model larger than the limit never fits":    {usage: usage("c", "hf://c", "12Gi"), wantErr: "LocalModelNodeGroup lru cannot hold hf://c (12Gi), which is larger than its storageLimit 10Gi"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			policy := tc.policy
			if policy == "" {
				policy = v1alpha1.EvictionPolicyLeastRecentlyUsed
			}
			reader := build(policy, tc.pinA)
			warnings, err := CheckStorageLimit(t.Context(), reader, reader, tc.uid, tc.old, tc.usage)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.wantWarning == "" {
				require.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			require.Contains(t, warnings[0], tc.wantWarning)
		})
	}
}

// Right after eviction is turned on the controller has not written the group's models yet.
func TestCheckStorageLimitBeforeTheFirstCount(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	group := nodeGroupAt("largest", "/mnt/models")
	group.Spec.StorageLimit = resource.MustParse("10Gi")
	group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLargestFirst}
	created := metav1.NewTime(evictionEpoch)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&group,
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"largest"},
		}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://b", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"largest"},
		}},
	).Build()
	usage := CacheUsage{SourceModelUri: "hf://c", StorageKey: v1alpha1.GetStorageKey("hf://c", nil), ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"largest"}}

	// The models on the nodes are those that the LocalModelNodes list for the group.
	require.NoError(t, reader.Create(t.Context(), &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "a", SourceModelUri: "hf://a", NodeGroup: "largest"},
			{ModelName: "b", SourceModelUri: "hf://b", NodeGroup: "largest"},
		}},
	}))
	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, usage)
	require.NoError(t, err, "the largest model is the new one, which must not be evicted for itself")
	require.Equal(t, []string{"LocalModelNodeGroup largest evicts hf://a (4Gi) to make room (policy LargestFirst)"}, warnings)
}

// The models of caches that the nodes do not hold yet wait for room in the order of their caches.
func TestCheckStorageLimitNamesTheModelsThatWaitedBefore(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	group := nodeGroupAt("largest", "/mnt/models")
	group.Spec.StorageLimit = resource.MustParse("10Gi")
	group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLargestFirst}
	created := metav1.NewTime(evictionEpoch)
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&group,
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"largest"},
		}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "b", UID: "uid-b", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://b", ModelSize: resource.MustParse("2Gi"), NodeGroups: []string{"largest"},
		}},
	).Build()
	usage := CacheUsage{SourceModelUri: "hf://c", StorageKey: v1alpha1.GetStorageKey("hf://c", nil), ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"largest"}}
	_, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, usage)
	require.EqualError(t, err, "LocalModelNodeGroup largest has no room for hf://c (8Gi) within its storageLimit 10Gi, even after evicting every model "+
		"cached before it that no Pod uses and no cache pins. Models that waited for room before it: hf://a (4Gi), hf://b (2Gi)")
}

// Caches created in the same second are admitted without seeing each other, so neither evicts the
// other.
func TestCheckStorageLimitCachesOfTheSameSecond(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	key := func(uri string) string { return v1alpha1.GetStorageKey(uri, nil) }
	group := nodeGroupAt("lru", "/mnt/models")
	group.Spec.StorageLimit = resource.MustParse("8Gi")
	group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: v1alpha1.EvictionPolicyLeastRecentlyUsed}
	group.Status.Models = []v1alpha1.NodeGroupModel{
		modelState(key("hf://a"), "4Gi", v1alpha1.NodeGroupModelInUse),
		modelState(key("hf://f"), "4Gi", v1alpha1.NodeGroupModelIdle),
	}
	earlier, now := metav1.NewTime(evictionEpoch), metav1.NewTime(evictionEpoch.Add(time.Hour))
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&group,
		&v1alpha1.LocalModelNamespaceCache{ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "ns", UID: "uid-a", CreationTimestamp: earlier}, Spec: v1alpha1.LocalModelNamespaceCacheSpec{
			SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"lru"},
		}},
		&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "f", UID: "uid-f", CreationTimestamp: now}, Spec: v1alpha1.LocalModelCacheSpec{
			SourceModelUri: "hf://f", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"lru"},
		}},
		volumeAt("a-lru-ns", "/mnt/models/models/"+key("hf://a"), affinityOf("lru"), "ns", "a-lru"),
		podMounting("ns", "vllm", "a-lru", corev1.PodRunning),
	).Build()
	usage := CacheUsage{SourceModelUri: "hf://e", StorageKey: key("hf://e"), ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"lru"}, Created: now}
	_, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, usage)
	require.EqualError(t, err, "LocalModelNodeGroup lru has no room for hf://e (4Gi) within its storageLimit 8Gi, even after evicting every model "+
		"cached before it that no Pod uses and no cache pins. In use or pinned: hf://a (4Gi)")

	usage.Created = metav1.NewTime(now.Add(time.Second))
	warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, usage)
	require.NoError(t, err, "a second later f was cached before e")
	require.Equal(t, []string{"LocalModelNodeGroup lru evicts hf://f (4Gi) to make room (policy LeastRecentlyUsed)"}, warnings)
}

// A cache that is being deleted has left the nodes already.
func TestCheckStorageLimitIgnoresCachesBeingDeleted(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	created, deleted := metav1.NewTime(evictionEpoch), metav1.NewTime(evictionEpoch.Add(time.Hour))
	for policy, models := range map[v1alpha1.EvictionPolicy][]v1alpha1.NodeGroupModel{
		v1alpha1.EvictionPolicyNone: nil,
		// The controller no longer lists the model of the cache that is being deleted.
		v1alpha1.EvictionPolicyLeastRecentlyUsed: {modelState(v1alpha1.GetStorageKey("hf://a", nil), "4Gi", v1alpha1.NodeGroupModelIdle)},
	} {
		t.Run(string(policy), func(t *testing.T) {
			group := nodeGroupAt("gpu", "/mnt/models")
			group.Spec.StorageLimit = resource.MustParse("10Gi")
			group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: policy}
			group.Status.Models = models
			reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&group,
				&v1alpha1.LocalModelCache{ObjectMeta: metav1.ObjectMeta{Name: "a", UID: "uid-a", CreationTimestamp: created}, Spec: v1alpha1.LocalModelCacheSpec{
					SourceModelUri: "hf://a", ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"gpu"},
				}},
				&v1alpha1.LocalModelCache{
					ObjectMeta: metav1.ObjectMeta{Name: "d", UID: "uid-d", CreationTimestamp: created, DeletionTimestamp: &deleted, Finalizers: []string{"foregroundDeletion"}},
					Spec:       v1alpha1.LocalModelCacheSpec{SourceModelUri: "hf://d", ModelSize: resource.MustParse("8Gi"), NodeGroups: []string{"gpu"}},
				},
			).Build()
			usage := CacheUsage{SourceModelUri: "hf://e", StorageKey: v1alpha1.GetStorageKey("hf://e", nil), ModelSize: resource.MustParse("4Gi"), NodeGroups: []string{"gpu"}}
			warnings, err := CheckStorageLimit(t.Context(), reader, reader, "", nil, usage)
			require.NoError(t, err, "a and e fit in 10Gi")
			require.Empty(t, warnings)
		})
	}
}
