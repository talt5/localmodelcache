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
	evicted := corev1.Toleration{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: ptr.To(int64(60))}

	require.Nil(t, NodeAgentTolerations(&LocalModelConfig{}, nil))

	config := &LocalModelConfig{Tolerations: []corev1.Toleration{team, gpu}}
	got := NodeAgentTolerations(config, []v1alpha1.LocalModelNodeGroup{group("a", gpu, evicted), group("b", everything)})
	require.ElementsMatch(t, []corev1.Toleration{team, gpu, evicted, everything}, got)
	again := NodeAgentTolerations(config, []v1alpha1.LocalModelNodeGroup{group("b", everything), group("a", evicted, gpu)})
	require.Equal(t, got, again, "another order would restart the agents")
	require.Empty(t, InvalidTolerations(got))

	for name, invalid := range map[string]corev1.Toleration{
		"no key":            {Value: "x"},
		"no key with Equal": {Operator: corev1.TolerationOpEqual},
		"key":               {Key: "not a key", Operator: corev1.TolerationOpExists},
		"value":             {Key: "team", Value: "not a value"},
		"value with Exists": {Key: "team", Operator: corev1.TolerationOpExists, Value: "ml"},
		"operator":          {Key: "team", Operator: "In"},
		"Gt":                {Key: "slots", Operator: corev1.TolerationOpGt, Value: "4"},
		"Lt":                {Key: "slots", Operator: corev1.TolerationOpLt, Value: "4"},
		"effect":            {Key: "team", Effect: "NoRun"},
		"seconds":           {Key: "team", Effect: corev1.TaintEffectNoSchedule, TolerationSeconds: ptr.To(int64(1))},
	} {
		t.Run("invalid "+name, func(t *testing.T) {
			config := &LocalModelConfig{Tolerations: []corev1.Toleration{invalid, team}}
			got := NodeAgentTolerations(config, []v1alpha1.LocalModelNodeGroup{group("bad", team, invalid), group("good", gpu)})
			require.ElementsMatch(t, []corev1.Toleration{team, gpu}, got)
			require.Equal(t, []corev1.Toleration{team}, NodeAgentTolerations(config, nil))
			require.Equal(t, []corev1.Toleration{invalid, team}, config.Tolerations, "the settings stay as they are")
			problems := InvalidTolerations([]corev1.Toleration{team, invalid})
			require.Len(t, problems, 1)
			require.Contains(t, problems[0], "tolerations[1]: ")
		})
	}
}
