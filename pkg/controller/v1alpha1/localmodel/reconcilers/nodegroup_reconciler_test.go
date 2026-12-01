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
	"context"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	clocktesting "k8s.io/utils/clock/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

var nodeGroupNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// sizedCache is a cache of hf://org/<name> created hoursAgo before nodeGroupNow.
func sizedCache(name, size string, hoursAgo int, groups ...string) *v1alpha1.LocalModelCache {
	cache := testCache(name, groups...)
	cache.Spec.ModelSize = resource.MustParse(size)
	cache.CreationTimestamp = metav1.NewTime(nodeGroupNow.Add(-time.Duration(hoursAgo) * time.Hour))
	return cache
}

// evictingGroup is the node group "a" at /mnt/models with the policy, a limit and models.
func evictingGroup(policy v1alpha1.EvictionPolicy, limit string, models ...v1alpha1.NodeGroupModel) *v1alpha1.LocalModelNodeGroup {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse(limit)
	group.Spec.Eviction = &v1alpha1.LocalModelEviction{Policy: policy}
	group.Spec.PersistentVolumeSpec.PersistentVolumeSource = corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/models"}}
	group.Status.Models = models
	return group
}

// groupModelStatus is the status of a 4Gi model, last used or evicted hoursAgo.
func groupModelStatus(name string, state v1alpha1.NodeGroupModelState, hoursAgo int) v1alpha1.NodeGroupModel {
	model := v1alpha1.NodeGroupModel{
		StorageKey: v1alpha1.GetStorageKey("hf://org/"+name, nil), SourceModelUri: "hf://org/" + name,
		Size: resource.MustParse("4Gi"), State: state,
	}
	at := metav1.NewTime(nodeGroupNow.Add(-time.Duration(hoursAgo) * time.Hour))
	switch state {
	case v1alpha1.NodeGroupModelIdle:
		model.LastUsedTime = &at
	case v1alpha1.NodeGroupModelEvicted:
		model.EvictionTime = &at
	}
	return model
}

// usedBy is a Pod in team that mounts the claim of the cache on group a, and the volume behind it.
func usedBy(cache string) []client.Object {
	claim := cache + "-a"
	return []client.Object{
		&corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: claim + "-team"},
			Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: "/mnt/models/models/" + v1alpha1.GetStorageKey("hf://org/"+cache, nil),
				}},
				NodeAffinity: testNodeGroup("a").Spec.PersistentVolumeSpec.NodeAffinity,
				ClaimRef:     &corev1.ObjectReference{Namespace: "team", Name: claim},
			},
		},
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "vllm-" + cache},
			Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true},
			}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		},
	}
}

// reconcileGroup reconciles the node group "a" and returns the result, the group and the events.
func reconcileGroup(t *testing.T, cl client.Client) (ctrl.Result, *v1alpha1.LocalModelNodeGroup, []string) {
	t.Helper()
	recorder := events.NewFakeRecorder(20)
	reconciler := &NodeGroupReconciler{
		Client: cl, APIReader: cl, Recorder: recorder, Log: logr.Discard(),
		Clock: clocktesting.NewFakePassiveClock(nodeGroupNow), UsageCheckInterval: time.Minute,
	}
	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "a"}})
	require.NoError(t, err)
	group := &v1alpha1.LocalModelNodeGroup{}
	require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "a"}, group))
	var recorded []string
	for len(recorder.Events) > 0 {
		recorded = append(recorded, <-recorder.Events)
	}
	return result, group, recorded
}

func states(group *v1alpha1.LocalModelNodeGroup) map[string]v1alpha1.NodeGroupModelState {
	got := map[string]v1alpha1.NodeGroupModelState{}
	for _, model := range group.Status.Models {
		got[model.SourceModelUri] = model.State
	}
	return got
}

func TestNodeGroupReconcilerWritesTheUsedSpace(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("10Gi")
	shared := sizedCache("one", "2Gi", 1, "a")
	shared.Name = "shared"
	cl := newLocalModelCacheClient(t, group, sizedCache("one", "4Gi", 1, "a"), shared, sizedCache("two", "3Gi", 1, "a", "b"),
		sizedCache("elsewhere", "50Gi", 1, "b"))

	result, group, recorded := reconcileGroup(t, cl)
	require.Zero(t, result.RequeueAfter, "a group that does not evict does not look for Pods")
	require.Empty(t, recorded)
	require.Equal(t, "7Gi", group.Status.Used.String(), "caches with the same source count once")
	require.Equal(t, "3Gi", group.Status.Available.String())
	require.Nil(t, group.Status.Models)

	over := testNodeGroup("a")
	over.Spec.StorageLimit = resource.MustParse("5Gi")
	cl = newLocalModelCacheClient(t, over, sizedCache("one", "7Gi", 1, "a"))
	_, over, _ = reconcileGroup(t, cl)
	require.Equal(t, "0", over.Status.Available.String(), "a group over its limit has nothing available")
}

func TestNodeGroupReconcilerEvicts(t *testing.T) {
	cl := newLocalModelCacheClient(t,
		evictingGroup(v1alpha1.EvictionPolicyLeastRecentlyUsed, "10Gi",
			groupModelStatus("one", v1alpha1.NodeGroupModelIdle, 5),
			groupModelStatus("two", v1alpha1.NodeGroupModelIdle, 1)),
		sizedCache("one", "4Gi", 10, "a"), sizedCache("two", "4Gi", 10, "a"), sizedCache("three", "4Gi", 0, "a"))

	result, group, recorded := reconcileGroup(t, cl)
	require.Equal(t, time.Minute, result.RequeueAfter, "the group looks for the Pods that use its models again")
	require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
		"hf://org/one": v1alpha1.NodeGroupModelEvicted, "hf://org/two": v1alpha1.NodeGroupModelIdle, "hf://org/three": v1alpha1.NodeGroupModelIdle,
	}, states(group))
	require.Equal(t, "8Gi", group.Status.Used.String())
	require.Equal(t, "2Gi", group.Status.Available.String())
	require.Equal(t, []string{"Normal Evicted LocalModelNodeGroup a removed the model from its nodes to make room for hf://org/three (policy LeastRecentlyUsed)"}, recorded)

	patches := 0
	counting := interceptor.NewClient(cl.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			patches++
			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})
	_, again, recorded := reconcileGroup(t, counting)
	require.Zero(t, patches, "nothing changed")
	require.Empty(t, recorded)
	require.True(t, equality.Semantic.DeepEqual(group.Status, again.Status))
}

func TestNodeGroupReconcilerKeepsModelsInUse(t *testing.T) {
	objects := append(usedBy("one"),
		evictingGroup(v1alpha1.EvictionPolicyLeastRecentlyUsed, "10Gi",
			groupModelStatus("one", v1alpha1.NodeGroupModelIdle, 5),
			groupModelStatus("two", v1alpha1.NodeGroupModelIdle, 1)),
		sizedCache("one", "4Gi", 10, "a"), sizedCache("two", "4Gi", 10, "a"), sizedCache("three", "4Gi", 0, "a"))
	_, group, _ := reconcileGroup(t, newLocalModelCacheClient(t, objects...))
	require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
		"hf://org/one": v1alpha1.NodeGroupModelInUse, "hf://org/two": v1alpha1.NodeGroupModelEvicted, "hf://org/three": v1alpha1.NodeGroupModelIdle,
	}, states(group))
	require.EqualValues(t, 1, group.Status.Models[0].UseCount+group.Status.Models[1].UseCount+group.Status.Models[2].UseCount)
}

func TestNodeGroupReconcilerRestoresAndWaits(t *testing.T) {
	t.Run("a Pod brings an evicted model back", func(t *testing.T) {
		objects := append(usedBy("two"),
			evictingGroup(v1alpha1.EvictionPolicyLeastRecentlyUsed, "8Gi",
				groupModelStatus("one", v1alpha1.NodeGroupModelIdle, 5),
				groupModelStatus("two", v1alpha1.NodeGroupModelEvicted, 2),
				groupModelStatus("three", v1alpha1.NodeGroupModelIdle, 1)),
			sizedCache("one", "4Gi", 10, "a"), sizedCache("two", "4Gi", 10, "a"), sizedCache("three", "4Gi", 10, "a"))
		_, group, recorded := reconcileGroup(t, newLocalModelCacheClient(t, objects...))
		require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
			"hf://org/one": v1alpha1.NodeGroupModelEvicted, "hf://org/two": v1alpha1.NodeGroupModelInUse, "hf://org/three": v1alpha1.NodeGroupModelIdle,
		}, states(group))
		require.ElementsMatch(t, []string{
			"Normal Evicted LocalModelNodeGroup a removed the model from its nodes to make room for hf://org/two (policy LeastRecentlyUsed)",
			"Normal Restored LocalModelNodeGroup a downloads the model again",
		}, recorded)
	})
	t.Run("a model waits while the others are in use", func(t *testing.T) {
		objects := append(append(usedBy("one"), usedBy("two")...),
			evictingGroup(v1alpha1.EvictionPolicyLeastRecentlyUsed, "8Gi",
				groupModelStatus("one", v1alpha1.NodeGroupModelInUse, 0),
				groupModelStatus("two", v1alpha1.NodeGroupModelEvicted, 2)),
			sizedCache("one", "4Gi", 10, "a"), sizedCache("two", "6Gi", 10, "a"))
		_, group, recorded := reconcileGroup(t, newLocalModelCacheClient(t, objects...))
		require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
			"hf://org/one": v1alpha1.NodeGroupModelInUse, "hf://org/two": v1alpha1.NodeGroupModelEvicted,
		}, states(group))
		require.Equal(t, []string{
			"Warning WaitingForSpace No room on LocalModelNodeGroup a within its storageLimit 8Gi: its other models are in use, pinned, no older than this one, or got the room first",
		}, recorded)
	})
}

// The first count after eviction is turned on finds the models that the nodes hold. A cache created
// since is new, as the webhook counted it.
func TestNodeGroupReconcilerFirstCount(t *testing.T) {
	onNodes := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "one", SourceModelUri: "hf://org/one", NodeGroup: "a"},
			{ModelName: "two", SourceModelUri: "hf://org/two", NodeGroup: "a"},
		}},
	}
	cl := newLocalModelCacheClient(t, evictingGroup(v1alpha1.EvictionPolicyLargestFirst, "10Gi"), onNodes,
		sizedCache("one", "4Gi", 10, "a"), sizedCache("two", "2Gi", 10, "a"), sizedCache("three", "8Gi", 0, "a"))

	_, group, recorded := reconcileGroup(t, cl)
	require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
		"hf://org/one": v1alpha1.NodeGroupModelEvicted, "hf://org/two": v1alpha1.NodeGroupModelIdle, "hf://org/three": v1alpha1.NodeGroupModelIdle,
	}, states(group), "the new model, the largest, evicts another rather than itself")
	require.Equal(t, []string{"Normal Evicted LocalModelNodeGroup a removed the model from its nodes to make room for hf://org/three (policy LargestFirst)"}, recorded)
}

// Two caches created together reach the reconciler in two passes. The first admits one, and the
// other waits rather than evicting it.
func TestNodeGroupReconcilerCachesCreatedTogether(t *testing.T) {
	objects := append(usedBy("one"),
		evictingGroup(v1alpha1.EvictionPolicyLeastRecentlyUsed, "8Gi", groupModelStatus("one", v1alpha1.NodeGroupModelInUse, 0)),
		sizedCache("one", "4Gi", 10, "a"), sizedCache("first", "4Gi", 0, "a"))
	cl := newLocalModelCacheClient(t, objects...)
	_, group, _ := reconcileGroup(t, cl)
	require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
		"hf://org/one": v1alpha1.NodeGroupModelInUse, "hf://org/first": v1alpha1.NodeGroupModelIdle,
	}, states(group))

	require.NoError(t, cl.Create(t.Context(), sizedCache("second", "4Gi", 0, "a")))
	_, group, recorded := reconcileGroup(t, cl)
	require.Equal(t, map[string]v1alpha1.NodeGroupModelState{
		"hf://org/one": v1alpha1.NodeGroupModelInUse, "hf://org/first": v1alpha1.NodeGroupModelIdle, "hf://org/second": v1alpha1.NodeGroupModelPending,
	}, states(group), "a model never evicts one cached in the same second")
	require.Equal(t, []string{
		"Warning WaitingForSpace No room on LocalModelNodeGroup a within its storageLimit 8Gi: its other models are in use, pinned, no older than this one, or got the room first",
	}, recorded)
}

func TestNodeGroupReconcilerForgetsModelsWithPolicyNone(t *testing.T) {
	group := evictingGroup(v1alpha1.EvictionPolicyNone, "10Gi", groupModelStatus("one", v1alpha1.NodeGroupModelEvicted, 1))
	result, group, _ := reconcileGroup(t, newLocalModelCacheClient(t, group, sizedCache("one", "4Gi", 1, "a"), sizedCache("two", "4Gi", 1, "a")))
	require.Zero(t, result.RequeueAfter)
	require.Nil(t, group.Status.Models)
	require.Equal(t, "8Gi", group.Status.Used.String(), "every model is on the nodes again")
}

func TestNodeGroupsOfACache(t *testing.T) {
	cache := testCache("one", "a", "b", "a")
	require.ElementsMatch(t, []ctrl.Request{
		{NamespacedName: types.NamespacedName{Name: "a"}}, {NamespacedName: types.NamespacedName{Name: "b"}},
	}, nodeGroupsOf(t.Context(), cache))
	namespaced := &v1alpha1.LocalModelNamespaceCache{Spec: v1alpha1.LocalModelNamespaceCacheSpec{NodeGroups: []string{"c"}}}
	require.Equal(t, []ctrl.Request{{NamespacedName: types.NamespacedName{Name: "c"}}}, nodeGroupsOf(t.Context(), namespaced))
}
