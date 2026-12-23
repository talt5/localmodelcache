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

package utils

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/utils"
)

// AgentDisabledValue is the value of the label by which the DaemonSet of a node agent selects its
// nodes when it should run on none. No node has it.
const AgentDisabledValue = "disabled"

// InvalidEntriesInterval is how often the events of WarnInvalidEntries are recorded again. The API
// server deletes an event after an hour by default.
const InvalidEntriesInterval = 30 * time.Minute

// WarnInvalidEntries tells the owner of entries that the API server would refuse that the agent is
// placed without them. All of them go into one event: the recorder counts another one for the same
// reason as a repetition, and drops its text.
func WarnInvalidEntries(recorder events.EventRecorder, log logr.Logger, owner client.Object, agent, reason string, problems []string) {
	if len(problems) == 0 {
		return
	}
	note := "The " + agent + " is placed without what is not valid: " + strings.Join(problems, "; ")
	log.Info(note, "reason", reason, "name", owner.GetName())
	if recorder != nil {
		recorder.Eventf(owner, nil, corev1.EventTypeWarning, reason, "PlaceNodeAgent", "%s", utils.EventNote(note))
	}
}

// AgentAffinity returns the affinity that runs the DaemonSet of a node agent on the nodes that any
// of the terms selects. Without terms it runs on no node, by selecting disabledKey, since an empty
// list of terms is not valid. The rest of the existing affinity stays.
func AgentAffinity(existing *corev1.Affinity, terms []corev1.NodeSelectorTerm, disabledKey string) *corev1.Affinity {
	affinity := existing.DeepCopy()
	if affinity == nil {
		affinity = &corev1.Affinity{}
	}
	if affinity.NodeAffinity == nil {
		affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	if len(terms) == 0 {
		terms = []corev1.NodeSelectorTerm{{
			MatchExpressions: []corev1.NodeSelectorRequirement{{
				Key:      disabledKey,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{AgentDisabledValue},
			}},
		}}
	}
	affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{NodeSelectorTerms: terms}
	return affinity
}

// UnionTolerations returns each toleration of the lists once, in an order that does not depend on
// theirs.
func UnionTolerations(lists ...[]corev1.Toleration) []corev1.Toleration {
	return uniqueSorted(slices.Concat(lists...))
}

// UnionTerms returns each node selector term of the lists once, in an order that does not depend on
// theirs.
func UnionTerms(lists ...[]corev1.NodeSelectorTerm) []corev1.NodeSelectorTerm {
	return uniqueSorted(slices.Concat(lists...))
}

// uniqueSorted returns each item once, ordered by its JSON. A DaemonSet restarts its Pods when its
// template changes, so the same items must give the same list.
func uniqueSorted[T any](items []T) []T {
	if len(items) == 0 {
		return nil
	}
	unique := make(map[string]T, len(items))
	for _, item := range items {
		// These types always encode.
		encoded, _ := json.Marshal(item)
		unique[string(encoded)] = item
	}
	sorted := make([]T, 0, len(unique))
	for _, key := range slices.Sorted(maps.Keys(unique)) {
		sorted = append(sorted, unique[key])
	}
	return sorted
}
