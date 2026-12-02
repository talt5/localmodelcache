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

package localmodelcache

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

// GroupModel is a model that the caches of a node group may place on its nodes: one folder, which
// caches with the same source share.
type GroupModel struct {
	StorageKey     string
	SourceModelUri string
	// Size is the largest modelSize among its caches.
	Size resource.Quantity
	// Requested is when the newest of its caches was created. LeastRecentlyUsed counts a model that
	// no Pod on a node used from then, and OldestFirst evicts by it.
	Requested metav1.Time
	// Pinned is true when one of its caches is pinned.
	Pinned bool
	// Caches are its caches, ordered by namespace and name.
	Caches []types.NamespacedName
}

// GroupModels returns the models of the caches that name the node group, ordered by storage key.
func GroupModels(usages []CacheUsage, nodeGroup string) []GroupModel {
	byKey := map[string]*GroupModel{}
	for i := range usages {
		usage := &usages[i]
		if !slices.Contains(usage.NodeGroups, nodeGroup) {
			continue
		}
		model, ok := byKey[usage.StorageKey]
		if !ok {
			model = &GroupModel{StorageKey: usage.StorageKey, SourceModelUri: usage.SourceModelUri, Size: usage.ModelSize}
			byKey[usage.StorageKey] = model
		}
		if usage.ModelSize.Cmp(model.Size) > 0 {
			model.Size = usage.ModelSize
		}
		if usage.Created.After(model.Requested.Time) {
			model.Requested = usage.Created
		}
		model.Pinned = model.Pinned || usage.Pinned
		model.Caches = append(model.Caches, usage.Cache)
	}
	models := make([]GroupModel, 0, len(byKey))
	for _, model := range byKey {
		slices.SortFunc(model.Caches, func(a, b types.NamespacedName) int {
			return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
		})
		models = append(models, *model)
	}
	slices.SortFunc(models, func(a, b GroupModel) int { return cmp.Compare(a.StorageKey, b.StorageKey) })
	return models
}

// Eviction is a model that a plan evicts from a node, and the model it makes room for. For is empty
// when the eviction brings the node within its storageLimit, which was lowered or which a model
// outgrew.
type Eviction struct {
	StorageKey string
	For        string
}

// NodePlan is what a node does next with the models of one of its node groups.
type NodePlan struct {
	// Kept are the models on the node, ordered by storage key: those it holds and keeps, and those
	// that get room now.
	Kept []string
	// Used is the size of the kept models.
	Used resource.Quantity
	// Evicted are the models that leave the node now.
	Evicted []Eviction
	// Admitted are the models that get room on the node now, in the order they got it.
	Admitted []string
	// Waiting are the models that want room on the node and did not get it.
	Waiting []string
	// Blocking are the kept models that the waiting ones could not take room from: those that Pods on
	// the node use, the pinned ones and those found on the disk, or all of them when nothing may be
	// evicted from the node.
	Blocking []string
}

// NodeModels is what the LocalModelNode of a node tells PlanNode.
type NodeModels struct {
	// Held are the storage keys of the models that the node holds or downloads, and of those that its
	// node agent found on its disk.
	Held sets.Set[string]
	// Found are those that the node agent reports it found on the disk while the spec did not list
	// them. It keeps their folders for a while, even once the spec drops them, so they are not evicted
	// while it reports them: it stops once it sees the spec list them.
	Found sets.Set[string]
	// Usage is what the node agent reports about the Pods on the node.
	Usage map[string]v1alpha1.ModelUsage
	// Observed is false until the node agent reports usage, and while it cannot tell which models
	// all Pods use: nothing is evicted from the node meanwhile.
	Observed bool
}

// plannedModel is a model while PlanNode decides about it.
type plannedModel struct {
	model  GroupModel
	usage  v1alpha1.ModelUsage
	onNode bool
	found  bool
}

// PlanNode decides which models of a node group a node holds.
//
// models are those of the group's caches that the node may hold, and node what its LocalModelNode
// tells about them.
//
// A model that the node does not hold is wanted when a Pod on the node uses it or a cache pins it.
// Those that Pods wait for get room first, then the pinned ones, each in the order of its newest
// cache. Each takes the room it needs from held models that no Pod on the node uses and no cache
// pins, in the order of the policy, or waits. A node over its storageLimit, which was lowered or
// which a model outgrew, evicts until it fits. Nothing is evicted when that is not enough.
func PlanNode(limit resource.Quantity, policy v1alpha1.EvictionPolicy, models []GroupModel, node NodeModels) NodePlan {
	planned := make([]*plannedModel, 0, len(models))
	var candidates []*plannedModel
	for _, model := range models {
		p := &plannedModel{
			model: model, usage: node.Usage[model.StorageKey], onNode: node.Held.Has(model.StorageKey), found: node.Found.Has(model.StorageKey),
		}
		planned = append(planned, p)
		if !p.onNode && p.wanted() {
			candidates = append(candidates, p)
		}
	}
	slices.SortFunc(planned, func(a, b *plannedModel) int { return cmp.Compare(a.model.StorageKey, b.model.StorageKey) })
	slices.SortFunc(candidates, func(a, b *plannedModel) int {
		return cmp.Or(compareTrueFirst(a.inUse(), b.inUse()), compareTrueFirst(a.model.Pinned, b.model.Pinned),
			a.model.Requested.Compare(b.model.Requested.Time), cmp.Compare(a.model.StorageKey, b.model.StorageKey))
	})
	evictable := func(p *plannedModel) bool {
		return node.Observed && policy.Evicts() && p.onNode && !p.found && !p.model.Pinned && !p.inUse()
	}

	plan := NodePlan{}
	for _, candidate := range candidates {
		need := usedBy(planned)
		need.Add(nonNegative(candidate.model.Size))
		need.Sub(limit)
		victims, ok := chooseVictims(need, planned, policy, evictable)
		if !ok {
			plan.Waiting = append(plan.Waiting, candidate.model.StorageKey)
			continue
		}
		for _, victim := range victims {
			victim.onNode = false
			plan.Evicted = append(plan.Evicted, Eviction{StorageKey: victim.model.StorageKey, For: candidate.model.StorageKey})
		}
		candidate.onNode = true
		plan.Admitted = append(plan.Admitted, candidate.model.StorageKey)
	}

	over := usedBy(planned)
	over.Sub(limit)
	if victims, ok := chooseVictims(over, planned, policy, evictable); ok {
		for _, victim := range victims {
			victim.onNode = false
			plan.Evicted = append(plan.Evicted, Eviction{StorageKey: victim.model.StorageKey})
		}
	}

	for _, p := range planned {
		if !p.onNode {
			continue
		}
		plan.Kept = append(plan.Kept, p.model.StorageKey)
		if len(plan.Waiting) > 0 && !evictable(p) {
			plan.Blocking = append(plan.Blocking, p.model.StorageKey)
		}
	}
	plan.Used = usedBy(planned)
	return plan
}

// inUse reports whether a Pod on the node uses the model.
func (p *plannedModel) inUse() bool {
	return p.usage.InUse()
}

// wanted reports whether a model that the node does not hold asks for room on it: a Pod on the
// node uses it, or a cache pins it.
func (p *plannedModel) wanted() bool {
	return p.inUse() || p.model.Pinned
}

// chooseVictims returns the models to evict to free need, in the order of the policy, or false
// when all the evictable ones together cannot. A victim that the others make unnecessary is left
// out.
func chooseVictims(need resource.Quantity, planned []*plannedModel, policy v1alpha1.EvictionPolicy, evictable func(*plannedModel) bool) ([]*plannedModel, bool) {
	if need.Sign() <= 0 {
		return nil, true
	}
	var order []*plannedModel
	for _, p := range planned {
		if evictable(p) {
			order = append(order, p)
		}
	}
	slices.SortFunc(order, evictionOrder(policy))

	var victims []*plannedModel
	freed := resource.Quantity{}
	for _, p := range order {
		if freed.Cmp(need) >= 0 {
			break
		}
		victims = append(victims, p)
		freed.Add(nonNegative(p.model.Size))
	}
	if freed.Cmp(need) < 0 {
		return nil, false
	}
	for i := len(victims) - 1; i >= 0; i-- {
		rest := freed.DeepCopy()
		rest.Sub(nonNegative(victims[i].model.Size))
		if rest.Cmp(need) >= 0 {
			freed = rest
			victims = slices.Delete(victims, i, i+1)
		}
	}
	return victims, true
}

// evictionOrder compares two models: the one the policy evicts first is less.
func evictionOrder(policy v1alpha1.EvictionPolicy) func(a, b *plannedModel) int {
	switch policy {
	case v1alpha1.EvictionPolicyLeastFrequentlyUsed:
		return func(a, b *plannedModel) int {
			return cmp.Or(cmp.Compare(a.usage.UseCount, b.usage.UseCount), byRecency(a, b))
		}
	case v1alpha1.EvictionPolicyOldestFirst:
		return func(a, b *plannedModel) int {
			return cmp.Or(a.model.Requested.Compare(b.model.Requested.Time), byRecency(a, b))
		}
	case v1alpha1.EvictionPolicyLargestFirst:
		return func(a, b *plannedModel) int {
			return cmp.Or(compareSizes(b.model.Size, a.model.Size), byRecency(a, b))
		}
	default:
		return byRecency
	}
}

// byRecency puts first the model used longest ago, then the larger one.
func byRecency(a, b *plannedModel) int {
	return cmp.Or(a.lastUse().Compare(b.lastUse()), compareSizes(b.model.Size, a.model.Size),
		cmp.Compare(a.model.StorageKey, b.model.StorageKey))
}

// lastUse is when a Pod on the node last used the model, or when its newest cache was created if
// that is later.
func (p *plannedModel) lastUse() time.Time {
	last := p.model.Requested.Time
	if used := p.usage.LastUsedTime; used != nil && used.After(last) {
		last = used.Time
	}
	return last
}

// usedBy sums the sizes of the models on the node.
func usedBy(planned []*plannedModel) resource.Quantity {
	used := resource.Quantity{Format: resource.BinarySI}
	for _, p := range planned {
		if p.onNode {
			used.Add(nonNegative(p.model.Size))
		}
	}
	return used
}

// Describe names the models with these storage keys, with their sizes, in the order of their URIs,
// for messages.
func Describe(models []GroupModel, storageKeys []string) string {
	names := make([]string, 0, len(storageKeys))
	for _, key := range storageKeys {
		if i := slices.IndexFunc(models, func(model GroupModel) bool { return model.StorageKey == key }); i >= 0 {
			size := models[i].Size.DeepCopy()
			names = append(names, models[i].SourceModelUri+" ("+size.String()+")")
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// nonNegative counts the negative size of a cache created before ValidateModelSize as zero.
func nonNegative(size resource.Quantity) resource.Quantity {
	if size.Sign() < 0 {
		return resource.Quantity{Format: size.Format}
	}
	return size
}

// compareSizes compares two sizes, counting negative ones as zero.
func compareSizes(a, b resource.Quantity) int {
	a, b = nonNegative(a), nonNegative(b)
	return a.Cmp(b)
}

func compareTrueFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}
