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
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	controllerutils "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/utils"
)

// CacheUsage is the disk space a node-local cache claims on each node of its node groups.
type CacheUsage struct {
	// Cache names the cache. Its namespace is empty for a LocalModelCache.
	Cache          types.NamespacedName
	SourceModelUri string
	// StorageKey is the folder that holds the model.
	StorageKey string
	ModelSize  resource.Quantity
	NodeGroups []string
	// Created is when the cache was created. It is zero for one that is being created.
	Created metav1.Time
	// Pinned is true when the cache has the pin label, which puts its model on every node of its node
	// groups and keeps it there.
	Pinned bool
}

// CacheUsageOf returns the usage of a cluster-scoped cache.
func CacheUsageOf(cache *v1alpha1.LocalModelCache) CacheUsage {
	return CacheUsage{
		Cache:          types.NamespacedName{Name: cache.Name},
		SourceModelUri: cache.Spec.SourceModelUri,
		StorageKey:     cache.Spec.StorageKey(),
		ModelSize:      cache.Spec.ModelSize,
		NodeGroups:     cache.Spec.NodeGroups,
		Created:        cache.CreationTimestamp,
		Pinned:         IsPinned(cache),
	}
}

// NamespaceCacheUsageOf returns the usage of a namespace-scoped cache. A shared-PVC cache has
// no node groups, so it claims nothing.
func NamespaceCacheUsageOf(cache *v1alpha1.LocalModelNamespaceCache) CacheUsage {
	return CacheUsage{
		Cache:          types.NamespacedName{Namespace: cache.Namespace, Name: cache.Name},
		SourceModelUri: cache.Spec.SourceModelUri,
		StorageKey:     cache.Spec.StorageKey(),
		ModelSize:      cache.Spec.ModelSize,
		NodeGroups:     cache.Spec.NodeGroups,
		Created:        cache.CreationTimestamp,
		Pinned:         IsPinned(cache),
	}
}

// IsPinned reports whether a cache has the pin label, which puts its model on every node of its node
// groups and keeps it there.
func IsPinned(cache metav1.Object) bool {
	return cache.GetLabels()[constants.PinnedLabelKey] == constants.PinnedLabelValue
}

// CheckStorageLimit returns an error when writing a cache would ask a node group for room that its
// nodes can never give, and warnings that tell where a pinned model evicts or waits. oldUsage is nil
// on create. uid identifies the stored copy of the cache, which is left out of the count. cached
// reads Nodes and LocalModelNodes; reader reads caches and node groups.
//
// Each node of a group holds the group's pinned models, and the others that Pods on it use. So the
// pinned models together must fit in the storageLimit, and so must any other model next to them.
// Caches with the same source share one folder on each node, so they count once, at the largest
// modelSize among them. Caches that are being deleted do not count: their folders leave the nodes
// as soon as the deletion starts. A write that does not raise what a group needs is always allowed,
// so caches that already exceed a limit can still be updated.
func CheckStorageLimit(ctx context.Context, cached, reader client.Reader, uid types.UID, oldUsage *CacheUsage, usage CacheUsage) ([]string, error) {
	if len(usage.NodeGroups) == 0 {
		return nil, nil
	}
	others, err := otherUsages(ctx, reader, uid)
	if err != nil {
		return nil, err
	}
	before := others
	if oldUsage != nil {
		before = append(append([]CacheUsage{}, others...), *oldUsage)
	}
	if oldUsage == nil && usage.Created.IsZero() {
		usage.Created = metav1.Now()
	}
	after := append(append([]CacheUsage{}, others...), usage)

	var warnings []string
	for _, name := range slices.Compact(slices.Sorted(slices.Values(usage.NodeGroups))) {
		nodeGroup := &v1alpha1.LocalModelNodeGroup{}
		if err := reader.Get(ctx, types.NamespacedName{Name: name}, nodeGroup); apierrors.IsNotFound(err) {
			continue // The reconciler reports missing node groups.
		} else if err != nil {
			return nil, err
		}
		warning, err := checkNodeGroup(ctx, cached, nodeGroup, GroupModels(before, name), GroupModels(after, name), usage.StorageKey)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			warnings = append(warnings, warning)
		}
	}
	return warnings, nil
}

// checkNodeGroup checks a write against one node group, given its models before and after it.
func checkNodeGroup(ctx context.Context, cached client.Reader, nodeGroup *v1alpha1.LocalModelNodeGroup, before, after []GroupModel, storageKey string) (string, error) {
	model := findModel(after, storageKey)
	if model == nil {
		return "", nil
	}
	old := findModel(before, storageKey)
	limit := nodeGroup.Spec.StorageLimit
	grew := old == nil || compareSizes(model.Size, old.Size) > 0
	if grew && compareSizes(model.Size, limit) > 0 {
		return "", fmt.Errorf("LocalModelNodeGroup %s cannot hold %s (%s), which is larger than its storageLimit %s",
			nodeGroup.Name, model.SourceModelUri, model.Size.String(), limit.String())
	}
	pinnedBefore, pinnedAfter := pinnedSize(before), pinnedSize(after)
	if pinnedAfter.Cmp(pinnedBefore) > 0 && pinnedAfter.Cmp(limit) > 0 {
		return "", fmt.Errorf("the pinned models of LocalModelNodeGroup %s go to every node and would need %s, more than its storageLimit %s: %s",
			nodeGroup.Name, pinnedAfter.String(), limit.String(), Describe(after, pinnedKeys(after)))
	}
	if !model.Pinned {
		need := pinnedAfter.DeepCopy()
		need.Add(nonNegative(model.Size))
		if grew && need.Cmp(limit) > 0 {
			return "", fmt.Errorf("LocalModelNodeGroup %s cannot hold %s (%s) next to its pinned models, which take %s of its storageLimit %s on every node: %s",
				nodeGroup.Name, model.SourceModelUri, model.Size.String(), pinnedAfter.String(), limit.String(), Describe(after, pinnedKeys(after)))
		}
		return "", nil
	}
	if old != nil && old.Pinned && !grew {
		return "", nil
	}
	evicts, waits, err := placeOnNodes(ctx, cached, nodeGroup, after, storageKey)
	if err != nil || len(waits)+len(evicts) == 0 {
		return "", err
	}
	if len(waits) > 0 && !nodeGroup.Spec.Evicts() {
		return "", fmt.Errorf("LocalModelNodeGroup %s has no room for the pinned model %s (%s) on %s, and its eviction policy is None",
			nodeGroup.Name, model.SourceModelUri, model.Size.String(), nodeNames(waits))
	}
	var notes []string
	if len(evicts) > 0 {
		notes = append(notes, fmt.Sprintf("evicts idle models to make room on %s (policy %s)", nodeNames(evicts), nodeGroup.Spec.GetEvictionPolicy()))
	}
	if len(waits) > 0 {
		notes = append(notes, fmt.Sprintf("waits for room on %s, where Pods use or caches pin the other models", nodeNames(waits)))
	}
	return fmt.Sprintf("LocalModelNodeGroup %s: the pinned model %s %s", nodeGroup.Name, model.SourceModelUri, strings.Join(notes, ", and ")), nil
}

// placeOnNodes plans each node of the group with the models after a write, and returns the nodes
// where the model with the storage key takes room from others and those where it waits for room.
func placeOnNodes(ctx context.Context, cached client.Reader, nodeGroup *v1alpha1.LocalModelNodeGroup, models []GroupModel, storageKey string) (evicts, waits []string, err error) {
	nodes := &corev1.NodeList{}
	if err := cached.List(ctx, nodes); err != nil {
		return nil, nil, err
	}
	localModelNodes := &v1alpha1.LocalModelNodeList{}
	if err := cached.List(ctx, localModelNodes); err != nil {
		return nil, nil, err
	}
	byName := make(map[string]*v1alpha1.LocalModelNode, len(localModelNodes.Items))
	for i := range localModelNodes.Items {
		byName[localModelNodes.Items[i].Name] = &localModelNodes.Items[i]
	}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if matches, err := controllerutils.CheckNodeAffinity(&nodeGroup.Spec.PersistentVolumeSpec, *node); err != nil || !matches {
			continue
		}
		held, usage, observed := NodeState(byName[node.Name])
		plan := PlanNode(nodeGroup.Spec.StorageLimit, nodeGroup.Spec.GetEvictionPolicy(), models, held, usage, observed)
		switch {
		case slices.Contains(plan.Waiting, storageKey):
			waits = append(waits, node.Name)
		case slices.ContainsFunc(plan.Evicted, func(eviction Eviction) bool { return eviction.For == storageKey }):
			evicts = append(evicts, node.Name)
		}
	}
	slices.Sort(evicts)
	slices.Sort(waits)
	return evicts, waits, nil
}

// NodeState returns what a LocalModelNode tells the planner: the storage keys of the models its
// node holds or downloads, what its node agent reports about their use, and whether it reports at
// all. A node without a LocalModelNode holds nothing.
func NodeState(localModelNode *v1alpha1.LocalModelNode) (sets.Set[string], map[string]v1alpha1.ModelUsage, bool) {
	held := sets.New[string]()
	usage := map[string]v1alpha1.ModelUsage{}
	if localModelNode == nil {
		return held, usage, false
	}
	for i := range localModelNode.Spec.LocalModels {
		held.Insert(localModelNode.Spec.LocalModels[i].StorageKey())
	}
	for _, use := range localModelNode.Status.ModelUsage {
		usage[use.StorageKey] = use
	}
	return held, usage, localModelNode.Status.UsageObservedTime != nil
}

// nodeNames names up to five nodes, for messages.
func nodeNames(names []string) string {
	const shown = 5
	noun := "node "
	if len(names) > 1 {
		noun = "nodes "
	}
	if len(names) <= shown {
		return noun + strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s%s and %d more", noun, strings.Join(names[:shown], ", "), len(names)-shown)
}

func findModel(models []GroupModel, storageKey string) *GroupModel {
	if i := slices.IndexFunc(models, func(model GroupModel) bool { return model.StorageKey == storageKey }); i >= 0 {
		return &models[i]
	}
	return nil
}

// pinnedSize sums the sizes of the pinned models.
func pinnedSize(models []GroupModel) resource.Quantity {
	total := resource.Quantity{Format: resource.BinarySI}
	for i := range models {
		if models[i].Pinned {
			total.Add(nonNegative(models[i].Size))
		}
	}
	return total
}

func pinnedKeys(models []GroupModel) []string {
	var keys []string
	for i := range models {
		if models[i].Pinned {
			keys = append(keys, models[i].StorageKey)
		}
	}
	return keys
}

// ValidateStorageParameters rejects an update that changes the storage parameters. Like the URI,
// they are part of the source, and the folder and volumes belong to the source a cache was created
// with.
func ValidateStorageParameters(oldStorage, storage *v1alpha1.LocalModelStorageSpec) error {
	if v1alpha1.GetStorageKey("", oldStorage) != v1alpha1.GetStorageKey("", storage) {
		return errors.New("storage.parameters are part of the model's source and cannot change: delete and recreate the cache")
	}
	return nil
}

// ValidateModelSize rejects a negative modelSize, which would make room for other models. oldSize
// is nil on create. A cache that already has one can be updated.
func ValidateModelSize(oldSize *resource.Quantity, size resource.Quantity) error {
	if size.Sign() >= 0 || (oldSize != nil && size.Cmp(*oldSize) == 0) {
		return nil
	}
	return fmt.Errorf("modelSize %s must not be negative", size.String())
}

// otherUsages lists the usage of every cache in the cluster except the one with the given UID and
// those that are being deleted.
func otherUsages(ctx context.Context, reader client.Reader, uid types.UID) ([]CacheUsage, error) {
	counts := func(cache metav1.Object) bool {
		return (uid == "" || cache.GetUID() != uid) && cache.GetDeletionTimestamp().IsZero()
	}
	var usages []CacheUsage
	caches := &v1alpha1.LocalModelCacheList{}
	if err := reader.List(ctx, caches); err != nil {
		return nil, err
	}
	for i := range caches.Items {
		if counts(&caches.Items[i]) {
			usages = append(usages, CacheUsageOf(&caches.Items[i]))
		}
	}
	namespaceCaches := &v1alpha1.LocalModelNamespaceCacheList{}
	if err := reader.List(ctx, namespaceCaches); err != nil {
		return nil, err
	}
	for i := range namespaceCaches.Items {
		if counts(&namespaceCaches.Items[i]) {
			usages = append(usages, NamespaceCacheUsageOf(&namespaceCaches.Items[i]))
		}
	}
	return usages, nil
}
