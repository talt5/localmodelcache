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
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
	"github.com/talt5/localmodelcache/pkg/utils"
)

// groupsWithLimit returns node groups with these names and a storageLimit, ordered as given.
func groupsWithLimit(limit string, names ...string) []*v1alpha1.LocalModelNodeGroup {
	groups := make([]*v1alpha1.LocalModelNodeGroup, 0, len(names))
	for _, name := range names {
		group := testNodeGroup(name)
		group.Spec.StorageLimit = resource.MustParse(limit)
		groups = append(groups, group)
	}
	return groups
}

func TestPlaceModels(t *testing.T) {
	cache := func(namespace, name, size string, pinned bool, groups ...string) LocalModelParams {
		uri := "hf://org/" + strings.TrimSuffix(name, "-copy")
		return LocalModelParams{
			Namespace: namespace, Name: name, SourceModelUri: uri, NodeGroups: groups,
			Usage: localmodelcache.CacheUsage{ModelSize: resource.MustParse(size), Pinned: pinned},
		}
	}
	info := func(namespace, name, group string) v1alpha1.LocalModelInfo {
		return v1alpha1.LocalModelInfo{Namespace: namespace, ModelName: name, SourceModelUri: "hf://org/" + strings.TrimSuffix(name, "-copy"), NodeGroup: group}
	}
	key := func(name string) string { return v1alpha1.GetStorageKey("hf://org/"+name, nil) }
	// node is a LocalModelNode that holds these models, and whose agent reports usage when observed.
	node := func(observed bool, usage []v1alpha1.ModelUsage, models ...v1alpha1.LocalModelInfo) *v1alpha1.LocalModelNode {
		localModelNode := &v1alpha1.LocalModelNode{Spec: v1alpha1.LocalModelNodeSpec{LocalModels: models}}
		localModelNode.Status.ModelUsage = usage
		if observed {
			localModelNode.Status.UsageObservedTime = ptr.To(metav1.Now())
		}
		return localModelNode
	}
	usedBy := func(name string, pods int32) v1alpha1.ModelUsage {
		return v1alpha1.ModelUsage{StorageKey: key(name), Pods: pods}
	}
	withStatus := func(localModelNode *v1alpha1.LocalModelNode, status map[string]v1alpha1.ModelStatus) *v1alpha1.LocalModelNode {
		localModelNode.Status.ModelStatus = status
		return localModelNode
	}
	tests := map[string]struct {
		nodeGroups []*v1alpha1.LocalModelNodeGroup
		caches     []LocalModelParams
		node       *v1alpha1.LocalModelNode
		want       []v1alpha1.LocalModelInfo
	}{
		"only the pinned models go to a new node": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			caches:     []LocalModelParams{cache("", "pinned", "4Gi", true, "a"), cache("", "other", "4Gi", false, "a")},
			want:       []v1alpha1.LocalModelInfo{info("", "pinned", "a")},
		},
		"the model of a Pod on the node goes to it": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			caches:     []LocalModelParams{cache("", "used", "4Gi", false, "a"), cache("", "other", "4Gi", false, "a")},
			node:       node(true, []v1alpha1.ModelUsage{usedBy("used", 1)}),
			want:       []v1alpha1.LocalModelInfo{info("", "used", "a")},
		},
		"the node keeps what it holds": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			caches:     []LocalModelParams{cache("", "held", "4Gi", false, "a"), cache("", "other", "4Gi", false, "a")},
			node:       node(true, nil, info("", "held", "a")),
			want:       []v1alpha1.LocalModelInfo{info("", "held", "a")},
		},
		"the models of other groups stay off": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			caches:     []LocalModelParams{cache("", "elsewhere", "4Gi", true, "b")},
			node:       node(true, []v1alpha1.ModelUsage{usedBy("elsewhere", 1)}),
			want:       []v1alpha1.LocalModelInfo{},
		},
		"a cache counts in the first of its groups that the node is in": {
			nodeGroups: groupsWithLimit("10Gi", "a", "b"),
			caches:     []LocalModelParams{cache("", "both", "4Gi", true, "c", "b", "a")},
			want:       []v1alpha1.LocalModelInfo{info("", "both", "b")},
		},
		"a node that left a group keeps what it holds for it": {
			caches: []LocalModelParams{cache("", "kept", "4Gi", false, "a"), cache("", "moved", "4Gi", false, "b")},
			node: withStatus(node(true, nil, info("", "kept", "a"), info("", "moved", "a")),
				map[string]v1alpha1.ModelStatus{"kept": v1alpha1.ModelDownloaded, "moved": v1alpha1.ModelDownloaded}),
			want: []v1alpha1.LocalModelInfo{info("", "kept", "a")},
		},
		"a node that left a group keeps only the models it has, downloads or needs": {
			caches: []LocalModelParams{
				cache("", "downloading", "1Gi", true, "a"), cache("", "failed", "1Gi", true, "a"), cache("", "pending", "1Gi", true, "a"),
				cache("", "unreported", "1Gi", true, "a"), cache("", "waited-for", "1Gi", true, "a"),
			},
			node: withStatus(node(true, []v1alpha1.ModelUsage{usedBy("waited-for", 1), usedBy("pending", 0)},
				info("", "downloading", "a"), info("", "failed", "a"), info("", "pending", "a"), info("", "unreported", "a"), info("", "waited-for", "a")),
				map[string]v1alpha1.ModelStatus{
					"downloading": v1alpha1.ModelDownloading, "failed": v1alpha1.ModelDownloadError,
					"pending": v1alpha1.ModelDownloadPending, "waited-for": v1alpha1.ModelDownloadPending,
				}),
			want: []v1alpha1.LocalModelInfo{info("", "downloading", "a"), info("", "waited-for", "a")},
		},
		"every cache of a model on the node is listed": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			caches:     []LocalModelParams{cache("", "model", "4Gi", true, "a"), cache("team", "model-copy", "2Gi", false, "a")},
			want:       []v1alpha1.LocalModelInfo{info("", "model", "a"), info("team", "model-copy", "a")},
		},
		"the model of a deleted cache leaves": {
			nodeGroups: groupsWithLimit("10Gi", "a"),
			node:       node(true, []v1alpha1.ModelUsage{usedBy("ghost", 1)}, info("", "ghost", "a")),
			want:       []v1alpha1.LocalModelInfo{},
		},
		"a Pod's model takes the room of an idle one": {
			nodeGroups: groupsWithLimit("4Gi", "a"),
			caches:     []LocalModelParams{cache("", "idle", "4Gi", false, "a"), cache("", "used", "4Gi", false, "a")},
			node:       node(true, []v1alpha1.ModelUsage{usedBy("used", 1)}, info("", "idle", "a")),
			want:       []v1alpha1.LocalModelInfo{info("", "used", "a")},
		},
		"nothing is evicted before the node agent reports usage": {
			nodeGroups: groupsWithLimit("4Gi", "a"),
			caches:     []LocalModelParams{cache("", "idle", "4Gi", false, "a"), cache("", "pinned", "4Gi", true, "a")},
			node:       node(false, nil, info("", "idle", "a")),
			want:       []v1alpha1.LocalModelInfo{info("", "idle", "a")},
		},
		"groups count on their own": {
			nodeGroups: groupsWithLimit("4Gi", "a", "b"),
			caches:     []LocalModelParams{cache("", "one", "4Gi", true, "a"), cache("", "two", "4Gi", true, "b")},
			want:       []v1alpha1.LocalModelInfo{info("", "one", "a"), info("", "two", "b")},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := placeModels(tc.nodeGroups, tc.caches, tc.node)
			if !reflect.DeepEqual(got.models, tc.want) {
				t.Fatalf("placeModels() = %+v, want %+v", got.models, tc.want)
			}
		})
	}
}

func TestPlaceModelsCopiesCredentials(t *testing.T) {
	cache := LocalModelParams{
		Name: "cache", SourceModelUri: "oci://registry.example/model:v1", NodeGroups: []string{"a"},
		ServiceAccountName: "downloader",
		ImagePullSecrets:   []corev1.LocalObjectReference{{Name: "reg-cred-b"}},
		Storage:            &v1alpha1.LocalModelStorageSpec{StorageKey: ptr.To("key")},
	}
	current := &v1alpha1.LocalModelNode{Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{{
		ModelName: "cache", SourceModelUri: cache.SourceModelUri, NodeGroup: "a",
		ImagePullSecrets: []corev1.LocalObjectReference{{Name: "reg-cred-a"}},
	}}}}
	got := placeModels(groupsWithLimit("10Gi", "a"), []LocalModelParams{cache}, current)
	want := []v1alpha1.LocalModelInfo{{
		ModelName: "cache", SourceModelUri: cache.SourceModelUri, NodeGroup: "a",
		ServiceAccountName: "downloader", ImagePullSecrets: cache.ImagePullSecrets, Storage: cache.Storage,
	}}
	if !reflect.DeepEqual(got.models, want) {
		t.Fatalf("placeModels() = %+v, want %+v", got.models, want)
	}
}

func testCache(name string, groups ...string) *v1alpha1.LocalModelCache {
	return &v1alpha1.LocalModelCache{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec:       v1alpha1.LocalModelCacheSpec{SourceModelUri: "hf://org/" + name, NodeGroups: groups},
	}
}

// pin labels a cache so that its model goes to every node of its groups.
func pin[T client.Object](cache T) T {
	labels := cache.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[constants.PinnedLabelKey] = constants.PinnedLabelValue
	cache.SetLabels(labels)
	return cache
}

// reconcileWorker reconciles the LocalModelNode "worker".
func reconcileWorker(t *testing.T, cl client.Client, apiReader client.Reader) error {
	t.Helper()
	reconciler := &NodeModelsReconciler{Client: cl, APIReader: apiReader, Log: logr.Discard()}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}})
	return err
}

// heldByWorker returns the models of the LocalModelNode "worker".
func heldByWorker(t *testing.T, cl client.Reader) []string {
	t.Helper()
	localModelNode := &v1alpha1.LocalModelNode{}
	if err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, localModelNode); err != nil {
		t.Fatalf("get LocalModelNode: %v", err)
	}
	names := make([]string, 0, len(localModelNode.Spec.LocalModels))
	for i := range localModelNode.Spec.LocalModels {
		names = append(names, localModelNode.Spec.LocalModels[i].GetStatusKey())
	}
	return names
}

func TestNodeModelsReconcilerCreatesTheWholeList(t *testing.T) {
	deleting := testCache("deleting", "a")
	deleting.Finalizers, deleting.DeletionTimestamp = []string{"test/finalizer"}, ptr.To(metav1.Now())
	shared := &v1alpha1.LocalModelNamespaceCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "shared"},
		Spec:       v1alpha1.LocalModelNamespaceCacheSpec{SourceModelUri: "hf://org/shared", PVCRef: ptr.To("claim")},
	}
	namespaced := &v1alpha1.LocalModelNamespaceCache{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "alpha"},
		Spec:       v1alpha1.LocalModelNamespaceCacheSpec{SourceModelUri: "hf://org/alpha", NodeGroups: []string{"a"}},
	}
	// One node group with an invalid affinity must not hold up the others.
	invalid := testNodeGroup("invalid")
	invalid.Spec.PersistentVolumeSpec.NodeAffinity.Required.NodeSelectorTerms[0].MatchExpressions[0].Operator = "Nonsense"

	cl := newLocalModelCacheClient(t, testNodeGroup("a"), invalid, testNode("worker", "a", corev1.ConditionTrue),
		pin(testCache("zulu", "a")), pin(testCache("elsewhere", "b")), pin(testCache("broken", "invalid")), testCache("unpinned", "a"),
		pin(deleting), shared, pin(namespaced))
	if err := reconcileWorker(t, cl, cl); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got, want := heldByWorker(t, cl), []string{"zulu", "team/alpha"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

func TestNodeModelsReconcilerSkipsNodesOutsideTheGroups(t *testing.T) {
	cl := newLocalModelCacheClient(t, testNodeGroup("a"), testNode("worker", "other", corev1.ConditionTrue), pin(testCache("one", "a")))
	if err := reconcileWorker(t, cl, cl); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, &v1alpha1.LocalModelNode{})
	if !apierr.IsNotFound(err) {
		t.Fatalf("get LocalModelNode: %v, want not found", err)
	}
}

// A node of a group needs its LocalModelNode before it holds a model: its node agent reports there
// the Pods that wait for one.
func TestNodeModelsReconcilerCreatesAnEmptyListForANodeOfAGroup(t *testing.T) {
	cl := newLocalModelCacheClient(t, testNodeGroup("a"), testNode("worker", "a", corev1.ConditionTrue), testCache("on-demand", "a"))
	if err := reconcileWorker(t, cl, cl); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got := heldByWorker(t, cl); len(got) != 0 {
		t.Fatalf("models = %v, want none", got)
	}
}

func TestNodeModelsReconcilerEmptiesTheList(t *testing.T) {
	// The API rejects a null list, so it must be patched to an empty one.
	held := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "ghost", SourceModelUri: "hf://org/ghost", NodeGroup: "a"},
		}},
	}
	cl := newLocalModelCacheClient(t, testNodeGroup("a"), testNode("worker", "a", corev1.ConditionTrue), held)
	if err := reconcileWorker(t, cl, cl); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got := heldByWorker(t, cl); len(got) != 0 {
		t.Fatalf("models = %v, want none", got)
	}
}

// staleReader returns an older copy of a LocalModelNode, as an informer that lags behind does.
type staleReader struct {
	client.Client
	stale *v1alpha1.LocalModelNode
}

func (c *staleReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if localModelNode, ok := obj.(*v1alpha1.LocalModelNode); ok {
		c.stale.DeepCopyInto(localModelNode)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestNodeModelsReconcilerNeverOverwritesANewerList(t *testing.T) {
	held := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{}},
	}
	cl := newLocalModelCacheClient(t, testNodeGroup("a"), testNode("worker", "a", corev1.ConditionTrue), pin(testCache("one", "a")), held)
	stale := &v1alpha1.LocalModelNode{}
	if err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, stale); err != nil {
		t.Fatalf("get LocalModelNode: %v", err)
	}
	newer := stale.DeepCopy()
	newer.Spec.LocalModels = []v1alpha1.LocalModelInfo{{ModelName: "newer", SourceModelUri: "hf://org/newer"}}
	if err := cl.Update(t.Context(), newer); err != nil {
		t.Fatalf("update LocalModelNode: %v", err)
	}

	err := reconcileWorker(t, &staleReader{Client: cl, stale: stale}, cl)
	if !apierr.IsConflict(err) {
		t.Fatalf("Reconcile() error = %v, want a conflict", err)
	}
	if got, want := heldByWorker(t, cl), []string{"newer"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
}

func TestNodeModelsReconcilerRemovedNode(t *testing.T) {
	held := func() *v1alpha1.LocalModelNode {
		return &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "uid"},
			Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{{ModelName: "one", SourceModelUri: "hf://org/one"}}},
		}
	}
	t.Run("is deleted", func(t *testing.T) {
		cl := newLocalModelCacheClient(t, held(), testCache("one", "a"))
		if err := reconcileWorker(t, cl, cl); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, &v1alpha1.LocalModelNode{}); !apierr.IsNotFound(err) {
			t.Fatalf("get LocalModelNode: %v, want not found", err)
		}
	})
	t.Run("is kept while the Node informer lags", func(t *testing.T) {
		cl := newLocalModelCacheClient(t, held(), testCache("one", "a"))
		apiReader := newLocalModelCacheClient(t, testNode("worker", "a", corev1.ConditionTrue))
		if err := reconcileWorker(t, cl, apiReader); err != nil {
			t.Fatalf("Reconcile() error = %v", err)
		}
		if got, want := heldByWorker(t, cl), []string{"one"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("models = %v, want %v", got, want)
		}
	})
}

func TestNodeModelsReconcilerEvictsFromTheNode(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("4Gi")
	sized := func(cache *v1alpha1.LocalModelCache) *v1alpha1.LocalModelCache {
		cache.Spec.ModelSize = resource.MustParse("4Gi")
		return cache
	}
	held := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "idle", SourceModelUri: "hf://org/idle", NodeGroup: "a"},
		}},
		Status: v1alpha1.LocalModelNodeStatus{
			ModelUsage:        []v1alpha1.ModelUsage{{StorageKey: v1alpha1.GetStorageKey("hf://org/used", nil), Pods: 1}},
			UsageObservedTime: ptr.To(metav1.Now()),
		},
	}
	cl := newLocalModelCacheClient(t, group, testNode("worker", "a", corev1.ConditionTrue),
		sized(testCache("idle", "a")), sized(testCache("used", "a")), sized(testCache("waits", "a")), held)
	recorder := events.NewFakeRecorder(10)
	reconciler := &NodeModelsReconciler{Client: cl, APIReader: cl, Recorder: recorder, Log: logr.Discard()}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got, want := heldByWorker(t, cl), []string{"used"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	if got, want := <-recorder.Events, "Normal Evicted Removed from node worker to make room for hf://org/used (4Gi) (LocalModelNodeGroup a, policy LeastRecentlyUsed)"; got != want {
		t.Fatalf("event = %q, want %q", got, want)
	}

	// A second Pod waits for another model while the first one uses its own.
	localModelNode := &v1alpha1.LocalModelNode{}
	if err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, localModelNode); err != nil {
		t.Fatalf("get LocalModelNode: %v", err)
	}
	localModelNode.Status.ModelUsage = append(localModelNode.Status.ModelUsage, v1alpha1.ModelUsage{StorageKey: v1alpha1.GetStorageKey("hf://org/waits", nil), Pods: 1})
	if err := cl.Status().Update(t.Context(), localModelNode); err != nil {
		t.Fatalf("update LocalModelNode status: %v", err)
	}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	if got, want := heldByWorker(t, cl), []string{"used"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	if got, want := <-recorder.Events, "Warning WaitingForSpace No room on node worker within the storageLimit 4Gi of LocalModelNodeGroup a. In use or pinned there: hf://org/used (4Gi)"; got != want {
		t.Fatalf("event = %q, want %q", got, want)
	}
}

func TestModelUsageChangedPredicate(t *testing.T) {
	node := func(observed bool, usage ...v1alpha1.ModelUsage) *v1alpha1.LocalModelNode {
		localModelNode := &v1alpha1.LocalModelNode{Status: v1alpha1.LocalModelNodeStatus{ModelUsage: usage}}
		if observed {
			localModelNode.Status.UsageObservedTime = ptr.To(metav1.Now())
		}
		return localModelNode
	}
	tests := map[string]struct {
		old, new *v1alpha1.LocalModelNode
		want     bool
	}{
		"a Pod starts to use a model":     {old: node(true), new: node(true, v1alpha1.ModelUsage{StorageKey: "a", Pods: 1, UseCount: 1}), want: true},
		"the last Pod stops":              {old: node(true, v1alpha1.ModelUsage{StorageKey: "a", Pods: 1}), new: node(true, v1alpha1.ModelUsage{StorageKey: "a"}), want: true},
		"the node agent starts to report": {old: node(false), new: node(true), want: true},
		"the node agent finds a model": {old: node(true), new: func() *v1alpha1.LocalModelNode {
			n := node(true)
			n.Status.FoundModels = []v1alpha1.FoundModel{{StorageKey: "a"}}
			return n
		}(), want: true},
		"the time of a report changes": {old: node(true), new: node(true)},
		"the state of a model changes": {old: node(true), new: func() *v1alpha1.LocalModelNode {
			n := node(true)
			n.Status.ModelStatus = map[string]v1alpha1.ModelStatus{"a": v1alpha1.ModelDownloaded}
			return n
		}(), want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := ModelUsageChangedPredicate().Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.want {
				t.Fatalf("ModelUsageChangedPredicate() = %v, want %v", got, tc.want)
			}
		})
	}
}

// A node keeps the complete folders its node agent finds on its disk, as after it registered again,
// when a cache of its groups has them; the others are not listed, and the node agent deletes them.
func TestPlaceModelsTakesBackFoundModels(t *testing.T) {
	cache := func(name string) LocalModelParams {
		return LocalModelParams{
			Name: name, SourceModelUri: "hf://org/" + name, NodeGroups: []string{"a"},
			Usage: localmodelcache.CacheUsage{ModelSize: resource.MustParse("4Gi")},
		}
	}
	found := func(name string) v1alpha1.FoundModel {
		return v1alpha1.FoundModel{StorageKey: v1alpha1.GetStorageKey("hf://org/"+name, nil), FoundTime: metav1.Now()}
	}
	localModelNode := &v1alpha1.LocalModelNode{Status: v1alpha1.LocalModelNodeStatus{
		FoundModels: []v1alpha1.FoundModel{found("kept"), found("used"), found("orphan")},
		// A Pod uses a model that the spec dropped a moment ago.
		ModelUsage:        []v1alpha1.ModelUsage{{StorageKey: v1alpha1.GetStorageKey("hf://org/used", nil), Pods: 1}},
		UsageObservedTime: ptr.To(metav1.Now()),
	}}
	got := placeModels(groupsWithLimit("10Gi", "a"), []LocalModelParams{cache("kept"), cache("used"), cache("other")}, localModelNode)
	want := []v1alpha1.LocalModelInfo{
		{ModelName: "kept", SourceModelUri: "hf://org/kept", NodeGroup: "a"},
		{ModelName: "used", SourceModelUri: "hf://org/used", NodeGroup: "a"},
	}
	if !reflect.DeepEqual(got.models, want) {
		t.Fatalf("placeModels() = %+v, want %+v", got.models, want)
	}
}

// A model found on a node's disk is taken back before it is evicted, so that the node agent deletes
// its folder before a download fills the disk: it keeps found folders for a while.
func TestPlaceModelsEvictsFoundModelsOnceTakenBack(t *testing.T) {
	idle := LocalModelParams{
		Name: "idle", SourceModelUri: "hf://org/idle", NodeGroups: []string{"a"},
		Usage: localmodelcache.CacheUsage{ModelSize: resource.MustParse("4Gi")},
	}
	pinned := LocalModelParams{
		Name: "pinned", SourceModelUri: "hf://org/pinned", NodeGroups: []string{"a"},
		Usage: localmodelcache.CacheUsage{ModelSize: resource.MustParse("8Gi"), Pinned: true},
	}
	observed := ptr.To(metav1.Now())
	localModelNode := &v1alpha1.LocalModelNode{Status: v1alpha1.LocalModelNodeStatus{
		FoundModels:       []v1alpha1.FoundModel{{StorageKey: idle.storageKey(), FoundTime: metav1.Now()}},
		UsageObservedTime: observed,
	}}
	groups := groupsWithLimit("10Gi", "a")
	idleInfo := v1alpha1.LocalModelInfo{ModelName: "idle", SourceModelUri: "hf://org/idle", NodeGroup: "a"}

	got := placeModels(groups, []LocalModelParams{idle, pinned}, localModelNode)
	if want := []v1alpha1.LocalModelInfo{idleInfo}; !reflect.DeepEqual(got.models, want) {
		t.Fatalf("first placeModels() = %+v, want %+v", got.models, want)
	}

	// The spec lists the model again, but the node agent has not seen it yet.
	localModelNode.Spec.LocalModels = got.models
	got = placeModels(groups, []LocalModelParams{idle, pinned}, localModelNode)
	if want := []v1alpha1.LocalModelInfo{idleInfo}; !reflect.DeepEqual(got.models, want) {
		t.Fatalf("placeModels() before the node agent reports = %+v, want %+v", got.models, want)
	}

	// The node agent no longer reports it as found.
	localModelNode = &v1alpha1.LocalModelNode{
		Spec:   v1alpha1.LocalModelNodeSpec{LocalModels: got.models},
		Status: v1alpha1.LocalModelNodeStatus{UsageObservedTime: observed},
	}
	got = placeModels(groups, []LocalModelParams{idle, pinned}, localModelNode)
	if want := []v1alpha1.LocalModelInfo{{ModelName: "pinned", SourceModelUri: "hf://org/pinned", NodeGroup: "a"}}; !reflect.DeepEqual(got.models, want) {
		t.Fatalf("second placeModels() = %+v, want %+v", got.models, want)
	}
}

// When only Pods that have not started hold the models in the way, the event says so: a Pod that
// needs two models that do not fit together never starts.
func TestNodeModelsReconcilerNamesModelsHeldForUnstartedPods(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("3Gi")
	sized := func(cache *v1alpha1.LocalModelCache, size string) *v1alpha1.LocalModelCache {
		cache.Spec.ModelSize = resource.MustParse(size)
		return cache
	}
	key := func(name string) string { return v1alpha1.GetStorageKey("hf://org/"+name, nil) }
	held := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "big", SourceModelUri: "hf://org/big", NodeGroup: "a"},
			{ModelName: "pinned", SourceModelUri: "hf://org/pinned", NodeGroup: "a"},
		}},
		Status: v1alpha1.LocalModelNodeStatus{
			ModelUsage: []v1alpha1.ModelUsage{
				{StorageKey: key("big"), Pods: 1, PendingPods: 1},
				{StorageKey: key("small"), Pods: 1, PendingPods: 1},
			},
			UsageObservedTime: ptr.To(metav1.Now()),
		},
	}
	cl := newLocalModelCacheClient(t, group, testNode("worker", "a", corev1.ConditionTrue),
		sized(testCache("big", "a"), "2Gi"), sized(testCache("small", "a"), "1Gi"), pin(sized(testCache("pinned", "a"), "1Gi")), held)
	recorder := events.NewFakeRecorder(10)
	reconciler := &NodeModelsReconciler{Client: cl, APIReader: cl, Recorder: recorder, Log: logr.Discard()}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}}); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	want := "Warning WaitingForSpace No room on node worker within the storageLimit 3Gi of LocalModelNodeGroup a. " +
		"In use or pinned there: hf://org/big (2Gi), hf://org/pinned (1Gi). Only Pods that have not started use hf://org/big (2Gi): " +
		"a Pod that needs models that do not fit together on one node never starts"
	if got := <-recorder.Events; got != want {
		t.Fatalf("event = %q, want %q", got, want)
	}
}

// The models of a node whose disk is missing are on it when it comes back, so none is evicted for
// another.
func TestNodeModelsReconcilerEvictsNothingFromAMissingDisk(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("2Gi")
	idle, wanted := testCache("idle", "a"), testCache("wanted", "a")
	idle.Spec.ModelSize, wanted.Spec.ModelSize = resource.MustParse("2Gi"), resource.MustParse("1Gi")
	localModelNode := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "idle", SourceModelUri: "hf://org/idle", NodeGroup: "a"},
		}},
		Status: v1alpha1.LocalModelNodeStatus{
			ModelUsage: []v1alpha1.ModelUsage{{StorageKey: v1alpha1.GetStorageKey("hf://org/wanted", nil), Pods: 1, PendingPods: 1}},
		},
	}
	localModelNode.Status.MarkModelDiskNotMounted("no disk", 1)
	cl := newLocalModelCacheClient(t, group, testNode("worker", "a", corev1.ConditionTrue), idle, wanted, localModelNode)
	recorder := events.NewFakeRecorder(5)
	reconciler := &NodeModelsReconciler{Client: cl, APIReader: cl, Recorder: recorder, Log: logr.Discard()}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}}); err != nil {
		t.Fatal(err)
	}
	want := "Warning WaitingForSpace No room on node worker within the storageLimit 2Gi of LocalModelNodeGroup a: " +
		"the disk of its models is not mounted, so nothing is evicted. On it: hf://org/idle (2Gi)"
	if got := <-recorder.Events; got != want {
		t.Fatalf("event = %q, want %q", got, want)
	}
	if err := cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, localModelNode); err != nil {
		t.Fatal(err)
	}
	if models := localModelNode.Spec.LocalModels; len(models) != 1 || models[0].ModelName != "idle" {
		t.Fatalf("models = %+v, want only idle", models)
	}
}

// The API server refuses an event with a longer note, so nobody would learn why a model waits on a
// node that holds many.
func TestWaitingNoteOfANodeWithManyModelsFitsAnEvent(t *testing.T) {
	group := testNodeGroup("a")
	group.Spec.StorageLimit = resource.MustParse("12Gi")
	localModelNode := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker"}, Status: v1alpha1.LocalModelNodeStatus{UsageObservedTime: ptr.To(metav1.Now())},
	}
	objects := make([]client.Object, 0, 16)
	objects = append(objects, group, testNode("worker", "a", corev1.ConditionTrue), localModelNode)
	for index := range 13 {
		cache := testCache(fmt.Sprintf("model-%02d", index), "a")
		cache.Spec.ModelSize = resource.MustParse("1Gi")
		cache.Spec.SourceModelUri = fmt.Sprintf("s3://ml-models-prod/vllm/meta-llama/Llama-3.3-70B-Instruct-variant-%02d/fp8/2026-12-01", index)
		objects = append(objects, cache)
		localModelNode.Status.ModelUsage = append(localModelNode.Status.ModelUsage, v1alpha1.ModelUsage{StorageKey: cache.Spec.StorageKey(), Pods: 1})
		if index < 12 {
			localModelNode.Spec.LocalModels = append(localModelNode.Spec.LocalModels, v1alpha1.LocalModelInfo{
				ModelName: cache.Name, SourceModelUri: cache.Spec.SourceModelUri, NodeGroup: "a",
			})
		}
	}
	cl := newLocalModelCacheClient(t, objects...)
	recorder := events.NewFakeRecorder(5)
	reconciler := &NodeModelsReconciler{Client: cl, APIReader: cl, Recorder: recorder, Log: logr.Discard()}
	if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Name: "worker"}}); err != nil {
		t.Fatal(err)
	}

	note, waits := strings.CutPrefix(<-recorder.Events, "Warning WaitingForSpace ")
	if !waits || !strings.HasPrefix(note, "No room on node worker") || len(note) != utils.MaxEventNote {
		t.Fatalf("got a note of %d bytes: %s", len(note), note)
	}
}
