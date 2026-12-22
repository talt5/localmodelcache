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

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func TestNodeAgentTolerations(t *testing.T) {
	group := func(name string, tolerations ...corev1.Toleration) v1alpha1.LocalModelNodeGroup {
		group := v1alpha1.LocalModelNodeGroup{Spec: v1alpha1.LocalModelNodeGroupSpec{Tolerations: tolerations}}
		group.Name = name
		return group
	}
	everything := corev1.Toleration{Operator: corev1.TolerationOpExists}
	gpu := corev1.Toleration{Key: "nvidia.com/gpu", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}
	team := corev1.Toleration{Key: "team", Value: "ml"}
	slots := corev1.Toleration{Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"}
	evicted := corev1.Toleration{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To(int64(60))}

	got, err := NodeAgentTolerations(&LocalModelConfig{}, nil)
	require.NoError(t, err)
	require.Nil(t, got)

	config := &LocalModelConfig{Tolerations: []corev1.Toleration{team, gpu}}
	got, err = NodeAgentTolerations(config, []v1alpha1.LocalModelNodeGroup{group("a", gpu, evicted), group("b", everything), group("c", slots)})
	require.NoError(t, err)
	require.ElementsMatch(t, []corev1.Toleration{team, gpu, evicted, everything, slots}, got)
	again, err := NodeAgentTolerations(config, []v1alpha1.LocalModelNodeGroup{group("c", slots), group("b", everything), group("a", evicted, gpu)})
	require.NoError(t, err)
	require.Equal(t, got, again, "another order would restart the agents")

	for name, invalid := range map[string]corev1.Toleration{
		"no key":            {Value: "x"},
		"no key with Equal": {Operator: corev1.TolerationOpEqual},
		"key":               {Key: "not a key", Operator: corev1.TolerationOpExists},
		"value":             {Key: "team", Value: "not a value"},
		"value with Exists": {Key: "team", Operator: corev1.TolerationOpExists, Value: "ml"},
		"operator":          {Key: "team", Operator: "In"},
		"number":            {Key: "slots", Operator: corev1.TolerationOpGt, Value: "many"},
		"effect":            {Key: "team", Effect: "NoRun"},
		"seconds":           {Key: "team", Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: ptr.To(int64(1))},
	} {
		t.Run("invalid "+name, func(t *testing.T) {
			got, err := NodeAgentTolerations(&LocalModelConfig{}, []v1alpha1.LocalModelNodeGroup{group("bad", team, invalid), group("good", gpu)})
			require.ErrorContains(t, err, "toleration 1 of LocalModelNodeGroup bad")
			require.ElementsMatch(t, []corev1.Toleration{team, gpu}, got)
		})
	}
}
