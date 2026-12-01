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

// GroupModel is a model that caches place on the nodes of a node group: one folder, which caches
// with the same source share.
type GroupModel struct {
	StorageKey     string
	SourceModelUri string
	// Size is the largest modelSize among its caches.
	Size resource.Quantity
	// Requested is when the newest of its caches was created. A new cache of a model asks for it.
	Requested metav1.Time
	// Pinned is true when one of its caches is pinned.
	Pinned bool
	// Caches are its caches, ordered by namespace and name.
	Caches []types.NamespacedName
}

// GroupModels returns the models that the caches place on the node group, ordered by storage key.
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

// Eviction is a model that a plan evicts, and the model it makes room for. For is empty when the
// eviction brings the group within its storageLimit, which was lowered or which a model outgrew.
type Eviction struct {
	StorageKey string
	For        string
}

// Plan is what a node group that evicts models does next.
type Plan struct {
	// Models is the next status.models, ordered by storage key.
	Models []v1alpha1.NodeGroupModel
	// Used is the size of the models on the nodes.
	Used resource.Quantity
	// Evicted are the models that leave the nodes now.
	Evicted []Eviction
	// Admitted are the models that get room now, in the order they got it: new ones, and evicted
	// ones that come back.
	Admitted []string
	// Restored are the evicted models that come back now.
	Restored []string
	// Waiting are the models that want room and did not get it.
	Waiting []string
}

// Model returns the planned state of a model, or nil.
func (p *Plan) Model(storageKey string) *v1alpha1.NodeGroupModel {
	i, found := slices.BinarySearchFunc(p.Models, storageKey, func(model v1alpha1.NodeGroupModel, key string) int {
		return cmp.Compare(model.StorageKey, key)
	})
	if !found {
		return nil
	}
	return &p.Models[i]
}

// Describe names the models, with their sizes, in the order of their URIs, for messages.
func (p *Plan) Describe(storageKeys []string) string {
	names := make([]string, 0, len(storageKeys))
	for _, key := range storageKeys {
		if model := p.Model(key); model != nil {
			size := model.Size.DeepCopy()
			names = append(names, model.SourceModelUri+" ("+size.String()+")")
		}
	}
	slices.Sort(names)
	return strings.Join(names, ", ")
}

// plannedModel is a model while PlanGroup decides about it.
type plannedModel struct {
	model  GroupModel
	status v1alpha1.NodeGroupModel
	inUse  bool
	// protected models are not evicted in this round: those admitted in it, and those that grew,
	// which would otherwise be evicted to make room for themselves.
	protected bool
}

// PlanGroup decides which models of a node group that evicts models are on its nodes.
//
// models are those of the group's caches, previous is the group's status.models, inUse the storage
// keys that Pods use now, and onNodes those that the LocalModelNodes list for the group. A model
// that previous does not list is on the nodes if they hold it, as when eviction was just turned on
// or the status was lost. Otherwise it is new, and waits for room.
//
// It counts the uses, then admits the models that want room: those Pods wait for, the pinned ones,
// then by the creation time of their newest cache those that wait and the evicted ones that a newer
// cache asks for. Each takes the room it needs from Idle models that no cache pins and that were
// asked for before it, in the order of the policy, or waits. A group over its storageLimit, which
// was lowered or which a model outgrew, evicts until it fits. Nothing is evicted when that is not
// enough.
func PlanGroup(limit resource.Quantity, policy v1alpha1.EvictionPolicy, models []GroupModel, previous []v1alpha1.NodeGroupModel, inUse, onNodes sets.Set[string], now metav1.Time) Plan {
	known := make(map[string]*v1alpha1.NodeGroupModel, len(previous))
	for i := range previous {
		known[previous[i].StorageKey] = &previous[i]
	}

	planned := make([]*plannedModel, 0, len(models))
	var candidates []*plannedModel
	for _, model := range models {
		p := &plannedModel{model: model, inUse: inUse.Has(model.StorageKey)}
		switch old, ok := known[model.StorageKey]; {
		case ok:
			p.status = *old.DeepCopy()
			p.protected = old.State.Present() && compareSizes(model.Size, old.Size) > 0
		case onNodes.Has(model.StorageKey):
			p.status.State = v1alpha1.NodeGroupModelIdle
		default:
			p.status.State = v1alpha1.NodeGroupModelPending
		}
		p.status.StorageKey, p.status.SourceModelUri = model.StorageKey, model.SourceModelUri
		p.status.Size, p.status.Pinned = model.Size, model.Pinned
		if p.status.State.Present() {
			p.setUse(now)
		} else if p.wanted() {
			candidates = append(candidates, p)
		}
		planned = append(planned, p)
	}
	slices.SortStableFunc(planned, func(a, b *plannedModel) int { return cmp.Compare(a.model.StorageKey, b.model.StorageKey) })

	plan := Plan{}
	used := usedBy(planned)
	slices.SortFunc(candidates, func(a, b *plannedModel) int {
		return cmp.Or(compareTrueFirst(a.inUse, b.inUse), compareTrueFirst(a.model.Pinned, b.model.Pinned),
			a.model.Requested.Compare(b.model.Requested.Time), cmp.Compare(a.model.StorageKey, b.model.StorageKey))
	})
	for _, candidate := range candidates {
		need := used.DeepCopy()
		need.Add(nonNegative(candidate.model.Size))
		need.Sub(limit)
		asked := candidate.askedAt(now)
		victims, ok := chooseVictims(need, planned, policy, func(p *plannedModel) bool { return p.model.Requested.Time.Before(asked) })
		if !ok {
			plan.Waiting = append(plan.Waiting, candidate.model.StorageKey)
			continue
		}
		for _, victim := range victims {
			victim.evict(now)
			plan.Evicted = append(plan.Evicted, Eviction{StorageKey: victim.model.StorageKey, For: candidate.model.StorageKey})
		}
		plan.Admitted = append(plan.Admitted, candidate.model.StorageKey)
		if candidate.status.State == v1alpha1.NodeGroupModelEvicted {
			plan.Restored = append(plan.Restored, candidate.model.StorageKey)
		}
		candidate.status.State, candidate.status.EvictionTime = v1alpha1.NodeGroupModelIdle, nil
		candidate.setUse(now)
		candidate.protected = true
		used = usedBy(planned)
	}

	over := used.DeepCopy()
	over.Sub(limit)
	if over.Sign() > 0 {
		victims, _ := chooseVictims(over, planned, policy, nil)
		for _, victim := range victims {
			victim.evict(now)
			plan.Evicted = append(plan.Evicted, Eviction{StorageKey: victim.model.StorageKey})
		}
	}

	plan.Models = make([]v1alpha1.NodeGroupModel, 0, len(planned))
	for _, p := range planned {
		plan.Models = append(plan.Models, p.status)
	}
	plan.Used = usedBy(planned)
	return plan
}

// wanted reports whether a model that is not on the nodes asks for room: a new model, or an evicted
// one that a Pod waits for, a cache pins, or a cache created after the eviction asks for. The API
// stores both times to the second, so a cache created in the second of the eviction asks for it too.
func (p *plannedModel) wanted() bool {
	switch p.status.State {
	case v1alpha1.NodeGroupModelPending:
		return true
	case v1alpha1.NodeGroupModelEvicted:
		evicted := p.status.EvictionTime
		return p.inUse || p.model.Pinned || (evicted != nil && !p.model.Requested.Time.Before(evicted.Time))
	}
	return false
}

// askedAt is when a model that wants room asked for it: now when a Pod waits for it or a cache pins
// it, and otherwise when its newest cache was created. It takes room only from models asked for
// before then, so that of two caches created together, which the webhook admits without seeing each
// other, the one that comes second waits rather than evicting the first.
func (p *plannedModel) askedAt(now metav1.Time) time.Time {
	if p.inUse || p.model.Pinned {
		return now.Time
	}
	return p.model.Requested.Time
}

// setUse sets the state of a model on the nodes from its use, and counts a use that starts.
func (p *plannedModel) setUse(now metav1.Time) {
	switch {
	case p.inUse && p.status.State != v1alpha1.NodeGroupModelInUse:
		p.status.UseCount++
		p.status.State = v1alpha1.NodeGroupModelInUse
	case !p.inUse && p.status.State == v1alpha1.NodeGroupModelInUse:
		stopped := now
		p.status.LastUsedTime = &stopped
		p.status.State = v1alpha1.NodeGroupModelIdle
	case !p.inUse:
		p.status.State = v1alpha1.NodeGroupModelIdle
	}
}

func (p *plannedModel) evict(now metav1.Time) {
	evicted := now
	p.status.State, p.status.EvictionTime = v1alpha1.NodeGroupModelEvicted, &evicted
}

// evictable reports whether the policy may evict the model now.
func (p *plannedModel) evictable() bool {
	return p.status.State == v1alpha1.NodeGroupModelIdle && !p.model.Pinned && !p.protected
}

// chooseVictims returns the models to evict to free need, in the order of the policy, or false
// when all of them together cannot. Only evictable models for which eligible, unless nil, is true
// are victims. A victim that the others make unnecessary is left out.
func chooseVictims(need resource.Quantity, planned []*plannedModel, policy v1alpha1.EvictionPolicy, eligible func(*plannedModel) bool) ([]*plannedModel, bool) {
	if need.Sign() <= 0 {
		return nil, true
	}
	var order []*plannedModel
	for _, p := range planned {
		if p.evictable() && (eligible == nil || eligible(p)) {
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
			return cmp.Or(cmp.Compare(a.status.UseCount, b.status.UseCount), byRecency(a, b))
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

// lastUse is when a Pod last used the model, or when its newest cache was created if that is later.
func (p *plannedModel) lastUse() time.Time {
	last := p.model.Requested.Time
	if used := p.status.LastUsedTime; used != nil && used.After(last) {
		last = used.Time
	}
	return last
}

// usedBy sums the sizes of the models on the nodes.
func usedBy(planned []*plannedModel) resource.Quantity {
	used := resource.Quantity{Format: resource.BinarySI}
	for _, p := range planned {
		if p.status.State.Present() {
			used.Add(nonNegative(p.model.Size))
		}
	}
	return used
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
