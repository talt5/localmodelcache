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

// use is what a node agent reports about a model. Options set its fields.
func use(key string, options ...func(*v1alpha1.ModelUsage)) v1alpha1.ModelUsage {
	usage := v1alpha1.ModelUsage{StorageKey: key}
	for _, option := range options {
		option(&usage)
	}
	return usage
}

func pods(count int32) func(*v1alpha1.ModelUsage) {
	return func(usage *v1alpha1.ModelUsage) { usage.Pods = count }
}

func lastUsed(h int) func(*v1alpha1.ModelUsage) {
	return func(usage *v1alpha1.ModelUsage) { t := hour(h); usage.LastUsedTime = &t }
}

func uses(count int64) func(*v1alpha1.ModelUsage) {
	return func(usage *v1alpha1.ModelUsage) { usage.UseCount = count }
}

func TestPlanNode(t *testing.T) {
	tests := map[string]struct {
		policy     v1alpha1.EvictionPolicy
		limit      string
		models     []GroupModel
		held       []string
		found      []string
		usage      []v1alpha1.ModelUsage
		unobserved bool

		wantKept     []string
		wantEvicted  []Eviction
		wantAdmitted []string
		wantWaiting  []string
		wantBlocking []string
		wantUsed     string
	}{
		"a model that nothing wants stays off the node": {
			models:   []GroupModel{groupModel("a", "4Gi", 1)},
			wantUsed: "0",
		},
		"the node keeps what it holds": {
			models:   []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 2)},
			held:     []string{"a", "b"},
			wantKept: []string{"a", "b"},
			wantUsed: "8Gi",
		},
		"a pinned model goes to the node": {
			models:       []GroupModel{pinned(groupModel("a", "4Gi", 1))},
			wantKept:     []string{"a"},
			wantAdmitted: []string{"a"},
			wantUsed:     "4Gi",
		},
		"the model of a Pod on the node goes to it": {
			models:       []GroupModel{groupModel("a", "4Gi", 1)},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1))},
			wantKept:     []string{"a"},
			wantAdmitted: []string{"a"},
			wantUsed:     "4Gi",
		},
		"a model used before but not now stays off": {
			models:   []GroupModel{groupModel("a", "4Gi", 1)},
			usage:    []v1alpha1.ModelUsage{use("a", lastUsed(3), uses(2))},
			wantUsed: "0",
		},
		"a Pod's model takes the room of the idle model used longest ago": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", lastUsed(3)), use("c", lastUsed(2))},
			wantKept:     []string{"a", "b"},
			wantEvicted:  []Eviction{{StorageKey: "c", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"a model that no Pod on the node used counts from its newest cache": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 5), groupModel("c", "4Gi", 4)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", lastUsed(3))},
			wantKept:     []string{"a", "b"},
			wantEvicted:  []Eviction{{StorageKey: "c", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"a model found on the disk counts, and is not evicted before the spec lists it again": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b"},
			found:        []string{"c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", pods(1)), use("c", lastUsed(1))},
			wantKept:     []string{"b", "c"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"b", "c"},
			wantUsed:     "8Gi",
		},
		"models that Pods on the node use are never evicted": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", pods(2)), use("c", pods(1))},
			wantKept:     []string{"b", "c"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"b", "c"},
			wantUsed:     "8Gi",
		},
		"pinned models are never evicted": {
			models:       []GroupModel{groupModel("a", "4Gi", 1), pinned(groupModel("p", "8Gi", 1))},
			held:         []string{"p"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1))},
			wantKept:     []string{"p"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"p"},
			wantUsed:     "8Gi",
		},
		"policy None evicts nothing": {
			policy:       v1alpha1.EvictionPolicyNone,
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("c", "8Gi", 1)},
			held:         []string{"c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1))},
			wantKept:     []string{"c"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"c"},
			wantUsed:     "8Gi",
		},
		"nothing is evicted before the node agent reports usage": {
			models:       []GroupModel{pinned(groupModel("a", "4Gi", 1)), groupModel("c", "8Gi", 1)},
			held:         []string{"c"},
			unobserved:   true,
			wantKept:     []string{"c"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"c"},
			wantUsed:     "8Gi",
		},
		"a model with room goes to the node before the node agent reports usage": {
			models:       []GroupModel{pinned(groupModel("a", "4Gi", 1)), groupModel("c", "4Gi", 1)},
			held:         []string{"c"},
			unobserved:   true,
			wantKept:     []string{"a", "c"},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"a model that a Pod waits for gets room before a pinned one": {
			models:       []GroupModel{pinned(groupModel("a", "6Gi", 1)), groupModel("b", "6Gi", 2)},
			usage:        []v1alpha1.ModelUsage{use("b", pods(1))},
			wantKept:     []string{"b"},
			wantAdmitted: []string{"b"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"b"},
			wantUsed:     "6Gi",
		},
		"pinned models get room in the order of their newest cache": {
			models:       []GroupModel{pinned(groupModel("a", "6Gi", 2)), pinned(groupModel("b", "6Gi", 1))},
			wantKept:     []string{"b"},
			wantAdmitted: []string{"b"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{"b"},
			wantUsed:     "6Gi",
		},
		"models asked for together get room in the order of their storage keys": {
			models:       []GroupModel{groupModel("b", "6Gi", 1), groupModel("a", "6Gi", 1)},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", pods(1))},
			wantKept:     []string{"a"},
			wantAdmitted: []string{"a"},
			wantWaiting:  []string{"b"},
			wantBlocking: []string{"a"},
			wantUsed:     "6Gi",
		},
		"a victim that the others make unnecessary stays": {
			models: []GroupModel{
				groupModel("a", "6Gi", 1), groupModel("x", "2Gi", 1), groupModel("y", "6Gi", 1), groupModel("z", "2Gi", 1),
			},
			held:         []string{"x", "y", "z"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("x", lastUsed(1)), use("y", lastUsed(2)), use("z", lastUsed(3))},
			wantKept:     []string{"a", "x", "z"},
			wantEvicted:  []Eviction{{StorageKey: "y", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "10Gi",
		},
		"LeastFrequentlyUsed evicts the model that Pods on the node started to use the fewest times": {
			policy:       v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			limit:        "8Gi",
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", uses(5), lastUsed(1)), use("c", uses(1), lastUsed(3))},
			wantKept:     []string{"a", "b"},
			wantEvicted:  []Eviction{{StorageKey: "c", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"LeastFrequentlyUsed breaks ties by recency": {
			policy:       v1alpha1.EvictionPolicyLeastFrequentlyUsed,
			limit:        "8Gi",
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", uses(2), lastUsed(1)), use("c", uses(2), lastUsed(3))},
			wantKept:     []string{"a", "c"},
			wantEvicted:  []Eviction{{StorageKey: "b", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"OldestFirst evicts the model whose newest cache was created first": {
			policy:       v1alpha1.EvictionPolicyOldestFirst,
			limit:        "8Gi",
			models:       []GroupModel{groupModel("a", "4Gi", 9), groupModel("b", "4Gi", 2), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", lastUsed(1)), use("c", lastUsed(5))},
			wantKept:     []string{"a", "b"},
			wantEvicted:  []Eviction{{StorageKey: "c", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "8Gi",
		},
		"LargestFirst evicts the largest model": {
			policy:       v1alpha1.EvictionPolicyLargestFirst,
			limit:        "8Gi",
			models:       []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "2Gi", 1), groupModel("c", "4Gi", 1)},
			held:         []string{"b", "c"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1)), use("b", lastUsed(1)), use("c", lastUsed(5))},
			wantKept:     []string{"a", "b"},
			wantEvicted:  []Eviction{{StorageKey: "c", For: "a"}},
			wantAdmitted: []string{"a"},
			wantUsed:     "6Gi",
		},
		"a node over its limit evicts down to it": {
			limit:       "6Gi",
			models:      []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1)},
			held:        []string{"a", "b"},
			usage:       []v1alpha1.ModelUsage{use("a", lastUsed(1)), use("b", lastUsed(2))},
			wantKept:    []string{"b"},
			wantEvicted: []Eviction{{StorageKey: "a"}},
			wantUsed:    "4Gi",
		},
		"a node over its limit with every model in use stays over": {
			limit:    "6Gi",
			models:   []GroupModel{groupModel("a", "4Gi", 1), groupModel("b", "4Gi", 1)},
			held:     []string{"a", "b"},
			usage:    []v1alpha1.ModelUsage{use("a", pods(1)), use("b", pods(1))},
			wantKept: []string{"a", "b"},
			wantUsed: "8Gi",
		},
		"a model larger than the limit waits and evicts nothing": {
			models:       []GroupModel{groupModel("a", "12Gi", 1), groupModel("b", "4Gi", 1)},
			held:         []string{"b"},
			usage:        []v1alpha1.ModelUsage{use("a", pods(1))},
			wantKept:     []string{"b"},
			wantWaiting:  []string{"a"},
			wantBlocking: []string{},
			wantUsed:     "4Gi",
		},
		"a held model whose cache is gone leaves": {
			models:   []GroupModel{groupModel("a", "4Gi", 1)},
			held:     []string{"a", "gone"},
			usage:    []v1alpha1.ModelUsage{use("gone", pods(1))},
			wantKept: []string{"a"},
			wantUsed: "4Gi",
		},
		"a negative size counts as zero": {
			limit:        "4Gi",
			models:       []GroupModel{groupModel("a", "-1Gi", 1), groupModel("b", "4Gi", 1)},
			held:         []string{"a"},
			usage:        []v1alpha1.ModelUsage{use("b", pods(1))},
			wantKept:     []string{"a", "b"},
			wantAdmitted: []string{"b"},
			wantUsed:     "4Gi",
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
			usage := map[string]v1alpha1.ModelUsage{}
			for _, u := range tc.usage {
				usage[u.StorageKey] = u
			}
			node := NodeModels{Held: sets.New(tc.held...).Insert(tc.found...), Found: sets.New(tc.found...), Usage: usage, Observed: !tc.unobserved}
			plan := PlanNode(resource.MustParse(limit), policy, tc.models, node)

			require.Equal(t, tc.wantKept, plan.Kept)
			require.Equal(t, tc.wantEvicted, plan.Evicted)
			require.Equal(t, tc.wantAdmitted, plan.Admitted)
			require.Equal(t, tc.wantWaiting, plan.Waiting)
			if tc.wantBlocking != nil || plan.Blocking != nil {
				require.ElementsMatch(t, tc.wantBlocking, plan.Blocking)
			}
			require.Zero(t, plan.Used.Cmp(resource.MustParse(tc.wantUsed)), "used = %s, want %s", plan.Used.String(), tc.wantUsed)
		})
	}
}

func TestDescribe(t *testing.T) {
	models := []GroupModel{groupModel("b", "4Gi", 1), groupModel("a", "2Gi", 1)}
	require.Equal(t, "hf://org/a (2Gi), hf://org/b (4Gi)", Describe(models, []string{"b", "a", "unknown"}))
	require.Empty(t, Describe(models, nil))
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
