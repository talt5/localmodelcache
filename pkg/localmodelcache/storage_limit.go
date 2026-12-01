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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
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
	// Pinned is true when the cache has the pin label, which keeps its model from being evicted.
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

// IsPinned reports whether a cache has the pin label, which keeps its model on the nodes.
func IsPinned(cache metav1.Object) bool {
	return cache.GetLabels()[constants.PinnedLabelKey] == constants.PinnedLabelValue
}

// CheckStorageLimit returns an error when writing a cache would push a node group over its
// storageLimit, and warnings that name the models a node group evicts to make room for it. oldUsage
// is nil on create. uid identifies the stored copy of the cache, which is left out of the count.
// cached reads volumes and LocalModelNodes; reader reads caches, node groups and Pods.
//
// Caches with the same source share one folder on each node, so they count once, at the
// largest modelSize among them. Caches that are being deleted do not count: their folders leave the
// nodes as soon as the deletion starts. A write that does not raise a group's total is always
// allowed, so caches that already exceed a limit can still be updated. A group whose eviction policy
// is not None counts only the models on its nodes, and refuses a write only when evicting every
// model that no Pod uses and no cache pins would not make room.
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
		// A cache that is created now asks for its model.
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
		if nodeGroup.Spec.Evicts() {
			warning, err := checkEviction(ctx, cached, reader, nodeGroup, before, after, oldUsage == nil, usage)
			if err != nil {
				return nil, err
			}
			if warning != "" {
				warnings = append(warnings, warning)
			}
			continue
		}
		total := GroupTotal(after, name)
		current := GroupTotal(before, name)
		if total.Cmp(current) <= 0 {
			continue
		}
		if limit := nodeGroup.Spec.StorageLimit; total.Cmp(limit) > 0 {
			return nil, fmt.Errorf("LocalModelNodeGroup %s: caching %s needs %s in total, which exceeds its storageLimit %s (in use: %s)",
				name, usage.SourceModelUri, total.String(), limit.String(), current.String())
		}
	}
	return warnings, nil
}

// checkEviction checks a write against a node group that evicts models. It counts the models on
// the group's nodes, and the model of a cache that is created even if the group evicted it, since
// the new cache asks for it. When the write raises that total over the limit, it plans as the
// controller will, with the Pods that use the models now, and returns the evictions as a warning.
func checkEviction(ctx context.Context, cached, reader client.Reader, nodeGroup *v1alpha1.LocalModelNodeGroup, before, after []CacheUsage, created bool, usage CacheUsage) (string, error) {
	limit := nodeGroup.Spec.StorageLimit
	absent := nodeGroup.AbsentModels()
	asked := ""
	if created {
		asked = usage.StorageKey
	}
	current := GroupTotal(usagesOnNodes(before, absent, ""), nodeGroup.Name)
	total := GroupTotal(usagesOnNodes(after, absent, asked), nodeGroup.Name)
	if total.Cmp(current) <= 0 || total.Cmp(limit) <= 0 {
		return "", nil
	}

	models := GroupModels(after, nodeGroup.Name)
	keys := sets.New[string]()
	for i := range models {
		keys.Insert(models[i].StorageKey)
	}
	groups := &v1alpha1.LocalModelNodeGroupList{}
	if err := reader.List(ctx, groups); err != nil {
		return "", err
	}
	inUse, err := ModelsInUse(ctx, cached, reader, nodeGroup, groups.Items, keys)
	if err != nil {
		return "", err
	}
	// The models that the status does not list yet are on the nodes if they hold them, as right
	// after eviction was turned on. The controller decides with the same input.
	onNodes, err := ModelsOnNodes(ctx, cached, nodeGroup.Name)
	if err != nil {
		return "", err
	}
	plan := PlanGroup(limit, nodeGroup.Spec.GetEvictionPolicy(), models, nodeGroup.Status.Models, inUse, onNodes, metav1.Now())

	if model := plan.Model(usage.StorageKey); model == nil || !model.State.Present() || plan.Used.Cmp(limit) > 0 {
		return "", noRoom(nodeGroup, &plan, usage)
	}
	if len(plan.Evicted) == 0 {
		return "", nil
	}
	evicted := make([]string, 0, len(plan.Evicted))
	for _, eviction := range plan.Evicted {
		evicted = append(evicted, eviction.StorageKey)
	}
	return fmt.Sprintf("LocalModelNodeGroup %s evicts %s to make room (policy %s)",
		nodeGroup.Name, plan.Describe(evicted), nodeGroup.Spec.GetEvictionPolicy()), nil
}

// noRoom explains why a node group that evicts models has no room for the model of a write: it is
// larger than the limit, or the models in use, pinned or admitted before it take the room. A model
// that waits for room could take it only from models cached before it.
func noRoom(nodeGroup *v1alpha1.LocalModelNodeGroup, plan *Plan, usage CacheUsage) error {
	limit := nodeGroup.Spec.StorageLimit
	size := usage.ModelSize.DeepCopy()
	victims := "every model that no Pod uses and no cache pins"
	if model := plan.Model(usage.StorageKey); model != nil {
		size = model.Size.DeepCopy()
		if !model.State.Present() {
			victims = "every model cached before it that no Pod uses and no cache pins"
		}
	}
	if compareSizes(size, limit) > 0 {
		return fmt.Errorf("LocalModelNodeGroup %s cannot hold %s (%s), which is larger than its storageLimit %s",
			nodeGroup.Name, usage.SourceModelUri, size.String(), limit.String())
	}
	var kept, before []string
	for i := range plan.Models {
		model := &plan.Models[i]
		if model.StorageKey != usage.StorageKey && (model.State == v1alpha1.NodeGroupModelInUse || (model.Pinned && model.State.Present())) {
			kept = append(kept, model.StorageKey)
		}
	}
	for _, key := range plan.Admitted {
		if key != usage.StorageKey && !slices.Contains(kept, key) {
			before = append(before, key)
		}
	}
	message := fmt.Sprintf("LocalModelNodeGroup %s has no room for %s (%s) within its storageLimit %s, even after evicting %s",
		nodeGroup.Name, usage.SourceModelUri, size.String(), limit.String(), victims)
	if len(kept) > 0 {
		message += ". In use or pinned: " + plan.Describe(kept)
	}
	if len(before) > 0 {
		message += ". Models that waited for room before it: " + plan.Describe(before)
	}
	return errors.New(message)
}

// usagesOnNodes leaves out the usages of models that a group keeps off its nodes, except the one
// asked for.
func usagesOnNodes(usages []CacheUsage, absent map[string]v1alpha1.NodeGroupModelState, asked string) []CacheUsage {
	return slices.DeleteFunc(slices.Clone(usages), func(usage CacheUsage) bool {
		_, gone := absent[usage.StorageKey]
		return gone && usage.StorageKey != asked
	})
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

// GroupTotal sums the model sizes cached on a node group, counting each folder once.
func GroupTotal(usages []CacheUsage, nodeGroup string) resource.Quantity {
	sizes := map[string]resource.Quantity{}
	for _, usage := range usages {
		for _, name := range usage.NodeGroups {
			if name != nodeGroup {
				continue
			}
			if size, ok := sizes[usage.StorageKey]; !ok || usage.ModelSize.Cmp(size) > 0 {
				sizes[usage.StorageKey] = usage.ModelSize
			}
		}
	}
	total := resource.Quantity{Format: resource.BinarySI}
	for _, size := range sizes {
		// Caches created before ValidateModelSize may have a negative size.
		if size.Sign() > 0 {
			total.Add(size)
		}
	}
	return total
}
