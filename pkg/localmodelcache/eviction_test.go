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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

var evictionEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// hour returns the time n hours after the epoch.
func hour(n int) metav1.Time {
	return metav1.NewTime(evictionEpoch.Add(time.Duration(n) * time.Hour))
}

func groupModel(key, size string, requested int) GroupModel {
	return GroupModel{StorageKey: key, SourceModelUri: "hf://org/" + key, Size: resource.MustParse(size), Requested: hour(requested)}
}

func pinned(model GroupModel) GroupModel {
	model.Pinned = true
	return model
}

// modelState is a status entry. Options set its other fields.
func modelState(key, size string, state v1alpha1.NodeGroupModelState, options ...func(*v1alpha1.NodeGroupModel)) v1alpha1.NodeGroupModel {
	model := v1alpha1.NodeGroupModel{StorageKey: key, SourceModelUri: "hf://org/" + key, Size: resource.MustParse(size), State: state}
	for _, option := range options {
		option(&model)
	}
	return model
}

func lastUsed(h int) func(*v1alpha1.NodeGroupModel) {
	return func(model *v1alpha1.NodeGroupModel) { t := hour(h); model.LastUsedTime = &t }
}

func evictedAt(h int) func(*v1alpha1.NodeGroupModel) {
	return func(model *v1alpha1.NodeGroupModel) { t := hour(h); model.EvictionTime = &t }
}

func uses(count int64) func(*v1alpha1.NodeGroupModel) {
	return func(model *v1alpha1.NodeGroupModel) { model.UseCount = count }
}

func TestPlanGroup(t *testing.T) {
	const (
		inUse   = v1alpha1.NodeGroupModelInUse
		idle    = v1alpha1.NodeGroupModelIdle
		evicted = v1alpha1.NodeGroupModelEvicted
		pending = v1alpha1.NodeGroupModelPending
	)
	now := hour(100)
	tests := map[string]struct {
		policy   v1alpha1.EvictionPolicy // LeastRecentlyUsed when empty
		limit    string                  // 10Gi when empty
		models   []GroupModel
		previous []v1alpha1.NodeGroupModel
		inUse    []string
		// onNodes are the models that the group's nodes hold.
		onNodes []string
		// want are the states of the models, wantEvicted the evictions.
		want         map[string]v1alpha1.NodeGroupModelState
		wantEvicted  []Eviction
		wantAdmitted []string
		wantRestored []string
		wantWaiting  []string
		wantUsed     string
	}{
		"a new model that fits evicts nothing": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "3Gi", 2)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle)},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantAdmitted: []string{"b"},
			wantUsed:     "7Gi",
		},
		"least recently used goes first": {
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, lastUsed(5)), modelState("b", "4Gi", idle, lastUsed(2)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"a model no Pod used counts from its newest cache": {
			models: []GroupModel{groupModel("a", "4Gi", 8), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle), modelState("b", "4Gi", idle, lastUsed(3)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"least frequently used goes first": {
			policy: v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, uses(5), lastUsed(1)), modelState("b", "4Gi", idle, uses(1), lastUsed(9)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"least frequently used breaks ties by recency": {
			policy: v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, uses(2), lastUsed(1)), modelState("b", "4Gi", idle, uses(2), lastUsed(9)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"oldest cache goes first, whatever its use": {
			policy: v1alpha1.EvictionPolicyOldestFirst,
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 5), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, lastUsed(90)), modelState("b", "4Gi", idle, lastUsed(6)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"largest goes first": {
			policy: v1alpha1.EvictionPolicyLargestFirst,
			models: []GroupModel{groupModel("a", "2Gi", 1), groupModel("b", "6Gi", 1), groupModel("c", "4Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "2Gi", idle, lastUsed(0)), modelState("b", "6Gi", idle, lastUsed(9)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "6Gi",
		},
		"a victim that is not needed stays": {
			models: []GroupModel{groupModel("a", "2Gi", 1), groupModel("b", "6Gi", 1), groupModel("c", "6Gi", 10)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "2Gi", idle, lastUsed(1)), modelState("b", "6Gi", idle, lastUsed(2)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "8Gi",
		},
		"models in use and pinned models stay, and the new one waits": {
			models:      []GroupModel{groupModel("a", "4Gi", 1), pinned(groupModel("b", "4Gi", 1)), groupModel("c", "4Gi", 10)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("b", "4Gi", idle)},
			inUse:       []string{"a"},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": inUse, "b": idle, "c": pending},
			wantWaiting: []string{"c"},
			wantUsed:    "8Gi",
		},
		"a waiting model gets the room once a Pod stops": {
			models:       []GroupModel{groupModel("a", "8Gi", 1), groupModel("b", "4Gi", 10)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "8Gi", inUse), modelState("b", "4Gi", pending)},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "b"}},
			wantAdmitted: []string{"b"},
			wantUsed:     "4Gi",
		},
		"Pods waiting for a model are served before older caches": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "6Gi", 2), groupModel("c", "6Gi", 3)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", inUse)},
			inUse:        []string{"a", "c"},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": inUse, "b": pending, "c": inUse},
			wantWaiting:  []string{"b"},
			wantAdmitted: []string{"c"},
			wantUsed:     "10Gi",
		},
		"a model admitted in this round is not evicted for the next one": {
			policy: v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			models: []GroupModel{groupModel("a", "4Gi", 0), groupModel("b", "4Gi", 2), groupModel("c", "4Gi", 3)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, uses(3), lastUsed(1)),
			},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "c"}},
			wantAdmitted: []string{"b", "c"},
			wantUsed:     "8Gi",
		},
		"a model that grew is not evicted to make room for itself": {
			policy: v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			models: []GroupModel{groupModel("a", "8Gi", 1), groupModel("b", "4Gi", 1)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, lastUsed(1)), modelState("b", "4Gi", idle, uses(5), lastUsed(9)),
			},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted},
			wantEvicted: []Eviction{{StorageKey: "b"}},
			wantUsed:    "8Gi",
		},
		"a Pod brings an evicted model back": {
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "6Gi", 1), groupModel("c", "4Gi", 1)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", idle, lastUsed(1)), modelState("b", "6Gi", evicted, evictedAt(2)),
				modelState("c", "4Gi", idle, lastUsed(3)),
			},
			inUse:        []string{"b"},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": inUse, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "b"}},
			wantRestored: []string{"b"},
			wantAdmitted: []string{"b"},
			wantUsed:     "10Gi",
		},
		"an evicted model waits while the others are in use": {
			models:      []GroupModel{groupModel("a", "8Gi", 1), groupModel("b", "6Gi", 1)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "8Gi", inUse), modelState("b", "6Gi", evicted, evictedAt(2))},
			inUse:       []string{"a", "b"},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": inUse, "b": evicted},
			wantWaiting: []string{"b"},
			wantUsed:    "8Gi",
		},
		"a new cache of an evicted model brings it back": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 6)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("b", "4Gi", evicted, evictedAt(5))},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantRestored: []string{"b"},
			wantAdmitted: []string{"b"},
			wantUsed:     "8Gi",
		},
		"an older cache of an evicted model does not": {
			models:   []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 4)},
			previous: []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("b", "4Gi", evicted, evictedAt(5))},
			want:     map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted},
			wantUsed: "4Gi",
		},
		"pinning an evicted model brings it back": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), pinned(groupModel("b", "4Gi", 1))},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("b", "4Gi", evicted, evictedAt(5))},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantRestored: []string{"b"},
			wantAdmitted: []string{"b"},
			wantUsed:     "8Gi",
		},
		"a lower limit evicts until the group fits": {
			limit:       "6Gi",
			models:      []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle, lastUsed(1)), modelState("b", "4Gi", idle, lastUsed(2))},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle},
			wantEvicted: []Eviction{{StorageKey: "a"}},
			wantUsed:    "4Gi",
		},
		"nothing is evicted when that cannot bring the group within its limit": {
			limit:  "6Gi",
			models: []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "1Gi", 1), groupModel("c", "4Gi", 1)},
			previous: []v1alpha1.NodeGroupModel{
				modelState("a", "4Gi", inUse), modelState("b", "1Gi", idle), modelState("c", "4Gi", inUse),
			},
			inUse:    []string{"a", "c"},
			want:     map[string]v1alpha1.NodeGroupModelState{"a": inUse, "b": idle, "c": inUse},
			wantUsed: "9Gi",
		},
		"the first count finds the models on the nodes, and evicts until the group fits": {
			models:      []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 2), groupModel("c", "4Gi", 3)},
			onNodes:     []string{"a", "b", "c"},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle, "c": idle},
			wantEvicted: []Eviction{{StorageKey: "a"}},
			wantUsed:    "8Gi",
		},
		"a model the status does not list is new unless the nodes hold it": {
			// The webhook counted a and b as on the nodes and c as new, and warned that c evicts a.
			policy:       v1alpha1.EvictionPolicyLargestFirst,
			models:       []GroupModel{groupModel("a", "4Gi", 0), groupModel("b", "2Gi", 0), groupModel("c", "8Gi", 1)},
			onNodes:      []string{"a", "b"},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": evicted, "b": idle, "c": idle},
			wantEvicted:  []Eviction{{StorageKey: "a", For: "c"}},
			wantAdmitted: []string{"c"},
			wantUsed:     "10Gi",
		},
		"a new model waits for room before the first count too": {
			models:      []GroupModel{groupModel("a", "6Gi", 0), groupModel("c", "6Gi", 1)},
			inUse:       []string{"a"},
			onNodes:     []string{"a"},
			want:        map[string]v1alpha1.NodeGroupModelState{"a": inUse, "c": pending},
			wantWaiting: []string{"c"},
			wantUsed:    "6Gi",
		},
		"a model the nodes hold but the status lost stays": {
			models:   []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 2)},
			previous: []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle)},
			onNodes:  []string{"a", "b"},
			want:     map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantUsed: "8Gi",
		},
		"caches created in the same second do not evict each other": {
			// The webhook admits two caches created together without seeing each other. f was
			// admitted first, so e waits rather than evicting it.
			models:      []GroupModel{groupModel("a", "4Gi", 1), groupModel("e", "4Gi", 5), groupModel("f", "4Gi", 5)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "4Gi", inUse), modelState("f", "4Gi", idle)},
			inUse:       []string{"a"},
			limit:       "8Gi",
			want:        map[string]v1alpha1.NodeGroupModelState{"a": inUse, "e": pending, "f": idle},
			wantWaiting: []string{"e"},
			wantUsed:    "8Gi",
		},
		"a waiting model takes no room from models asked for after it": {
			models:      []GroupModel{groupModel("a", "6Gi", 2), groupModel("b", "4Gi", 3)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "6Gi", pending), modelState("b", "4Gi", idle)},
			limit:       "8Gi",
			want:        map[string]v1alpha1.NodeGroupModelState{"a": pending, "b": idle},
			wantWaiting: []string{"a"},
			wantUsed:    "4Gi",
		},
		"a Pod takes room from models asked for after the model's caches": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 50)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", evicted, evictedAt(2)), modelState("b", "4Gi", idle)},
			inUse:        []string{"a"},
			limit:        "4Gi",
			want:         map[string]v1alpha1.NodeGroupModelState{"a": inUse, "b": evicted},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "a"}},
			wantAdmitted: []string{"a"},
			wantRestored: []string{"a"},
			wantUsed:     "4Gi",
		},
		"a pinned model takes room from models asked for after its caches": {
			models:       []GroupModel{pinned(groupModel("a", "4Gi", 1)), groupModel("b", "4Gi", 50)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", evicted, evictedAt(2)), modelState("b", "4Gi", idle)},
			limit:        "4Gi",
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": evicted},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "a"}},
			wantAdmitted: []string{"a"},
			wantRestored: []string{"a"},
			wantUsed:     "4Gi",
		},
		"a cache created in the second of the eviction does not push out a model asked for then": {
			models:      []GroupModel{groupModel("a", "4Gi", 1), groupModel("x", "4Gi", 5), groupModel("y", "4Gi", 5)},
			previous:    []v1alpha1.NodeGroupModel{modelState("a", "4Gi", inUse), modelState("x", "4Gi", evicted, evictedAt(5)), modelState("y", "4Gi", idle)},
			inUse:       []string{"a"},
			limit:       "8Gi",
			want:        map[string]v1alpha1.NodeGroupModelState{"a": inUse, "x": evicted, "y": idle},
			wantWaiting: []string{"x"},
			wantUsed:    "8Gi",
		},
		"a cache created in the second of the eviction asks for the model": {
			// Times are stored to the second, so the cache may be newer than it looks.
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 5)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("b", "4Gi", evicted, evictedAt(5))},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantAdmitted: []string{"b"},
			wantRestored: []string{"b"},
			wantUsed:     "8Gi",
		},
		"a negative size counts as zero": {
			models:       []GroupModel{groupModel("a", "-1Gi", 1), groupModel("b", "10Gi", 2)},
			previous:     []v1alpha1.NodeGroupModel{modelState("a", "-1Gi", idle)},
			want:         map[string]v1alpha1.NodeGroupModelState{"a": idle, "b": idle},
			wantAdmitted: []string{"b"},
			wantUsed:     "10Gi",
		},
		"models of deleted caches are dropped": {
			models:   []GroupModel{groupModel("a", "4Gi", 1)},
			previous: []v1alpha1.NodeGroupModel{modelState("a", "4Gi", idle), modelState("gone", "4Gi", evicted, evictedAt(1))},
			want:     map[string]v1alpha1.NodeGroupModelState{"a": idle},
			wantUsed: "4Gi",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			policy, limit := tc.policy, tc.limit
			if policy == "" {
				policy = v1alpha1.EvictionPolicyLeastRecentlyUsed
			}
			if limit == "" {
				limit = "10Gi"
			}
			plan := PlanGroup(resource.MustParse(limit), policy, tc.models, tc.previous, sets.New(tc.inUse...), sets.New(tc.onNodes...), now)

			got := map[string]v1alpha1.NodeGroupModelState{}
			keys := make([]string, 0, len(plan.Models))
			for _, model := range plan.Models {
				got[model.StorageKey] = model.State
				keys = append(keys, model.StorageKey)
			}
			require.Equal(t, tc.want, got)
			require.IsIncreasing(t, keys, "models are ordered by storage key")
			require.Equal(t, tc.wantEvicted, plan.Evicted)
			require.Equal(t, tc.wantAdmitted, plan.Admitted)
			require.Equal(t, tc.wantRestored, plan.Restored)
			require.Equal(t, tc.wantWaiting, plan.Waiting)
			require.Zero(t, plan.Used.Cmp(resource.MustParse(tc.wantUsed)), "used = %s, want %s", plan.Used.String(), tc.wantUsed)
			for _, eviction := range plan.Evicted {
				require.Equal(t, &now, plan.Model(eviction.StorageKey).EvictionTime)
			}
		})
	}
}

func TestPlanGroupCountsUses(t *testing.T) {
	now := hour(100)
	models := []GroupModel{groupModel("a", "4Gi", 1)}
	previous := []v1alpha1.NodeGroupModel{modelState("a", "4Gi", v1alpha1.NodeGroupModelIdle, uses(2), lastUsed(1))}

	started := PlanGroup(resource.MustParse("10Gi"), v1alpha1.EvictionPolicyLeastRecentlyUsed, models, previous, sets.New("a"), nil, now)
	require.Equal(t, modelState("a", "4Gi", v1alpha1.NodeGroupModelInUse, uses(3), lastUsed(1)), started.Models[0],
		"a Pod that starts to use the model counts once")

	still := PlanGroup(resource.MustParse("10Gi"), v1alpha1.EvictionPolicyLeastRecentlyUsed, models, started.Models, sets.New("a"), nil, hour(101))
	require.Equal(t, started.Models, still.Models, "nothing changes while Pods use it")

	stopped := PlanGroup(resource.MustParse("10Gi"), v1alpha1.EvictionPolicyLeastRecentlyUsed, models, still.Models, nil, nil, hour(102))
	require.Equal(t, modelState("a", "4Gi", v1alpha1.NodeGroupModelIdle, uses(3), lastUsed(102)), stopped.Models[0],
		"the time the last Pod stopped is kept")
}

func TestPlanGroupCopiesTheModel(t *testing.T) {
	model := pinned(groupModel("a", "4Gi", 1))
	model.SourceModelUri = "hf://org/renamed"
	plan := PlanGroup(resource.MustParse("10Gi"), v1alpha1.EvictionPolicyLeastRecentlyUsed, []GroupModel{model},
		[]v1alpha1.NodeGroupModel{modelState("a", "2Gi", v1alpha1.NodeGroupModelIdle)}, nil, nil, hour(100))
	require.Equal(t, []v1alpha1.NodeGroupModel{{
		StorageKey: "a", SourceModelUri: "hf://org/renamed", Size: resource.MustParse("4Gi"),
		State: v1alpha1.NodeGroupModelIdle, Pinned: true,
	}}, plan.Models)
}

func TestGroupModels(t *testing.T) {
	usage := func(namespace, name, uri, size string, created int, groups ...string) CacheUsage {
		return CacheUsage{
			Cache:          types.NamespacedName{Namespace: namespace, Name: name},
			SourceModelUri: uri, StorageKey: v1alpha1.GetStorageKey(uri, nil),
			ModelSize: resource.MustParse(size), NodeGroups: groups, Created: hour(created),
		}
	}
	pinnedUsage := usage("team", "a-pinned", "hf://org/a", "1Gi", 1, "gpu")
	pinnedUsage.Pinned = true
	usages := []CacheUsage{
		usage("", "a", "hf://org/a", "4Gi", 3, "gpu", "gpu"),
		usage("team", "a", "hf://org/a", "6Gi", 2, "gpu"),
		pinnedUsage,
		usage("", "b", "hf://org/b", "-1Gi", 5, "cpu", "gpu"),
		usage("", "elsewhere", "hf://org/c", "1Gi", 9, "cpu"),
		usage("team", "shared", "hf://org/d", "1Gi", 9),
	}
	got := GroupModels(usages, "gpu")
	want := []GroupModel{
		{
			StorageKey: v1alpha1.GetStorageKey("hf://org/a", nil), SourceModelUri: "hf://org/a", Size: resource.MustParse("6Gi"),
			Requested: hour(3), Pinned: true,
			Caches: []types.NamespacedName{{Name: "a"}, {Namespace: "team", Name: "a"}, {Namespace: "team", Name: "a-pinned"}},
		},
		{
			// Caches created before ValidateModelSize may have a negative size. Sums count it as zero.
			StorageKey: v1alpha1.GetStorageKey("hf://org/b", nil), SourceModelUri: "hf://org/b", Size: resource.MustParse("-1Gi"),
			Requested: hour(5), Caches: []types.NamespacedName{{Name: "b"}},
		},
	}
	if want[0].StorageKey > want[1].StorageKey {
		want[0], want[1] = want[1], want[0]
	}
	require.Equal(t, want, got)
}
