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

package captureconfig

import (
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

func testPlan() Plan {
	return Plan{
		Version:     PlanVersion,
		TargetImage: "registry.example/team/kernel-cache-qwen:85469f6665",
		CachePaths: []v1alpha1.KernelCachePath{{
			ContainerName: "vllm",
			ContainerPath: "/var/cache/vllm",
			OCIPath:       "io.vllm.cache",
		}},
		Volumes:     []Volume{{Name: "kernel-cache-runtime-0"}},
		RuntimeInfo: RuntimeInfo{CommandHash: "command", ModelURIHash: "model", RuntimeEnvHash: "env"},
	}
}

// The webhook writes the plan into the linker, and the controller reads it from there.
func TestPlanOfAPod(t *testing.T) {
	want := testPlan()
	value, err := MarshalPlan(want)
	require.NoError(t, err)
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		InitContainers: []corev1.Container{{Name: gpumodel.LinkerContainerName, Env: []corev1.EnvVar{{Name: PlanEnv, Value: value}}}},
		Containers:     []corev1.Container{{Name: "vllm"}},
	}}

	got, found, err := PlanOf(pod)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, want, got)

	for name, other := range map[string]*corev1.Pod{
		"no linker":           {Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "vllm", Env: []corev1.EnvVar{{Name: PlanEnv, Value: value}}}}}},
		"a linker of no plan": {Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: gpumodel.LinkerContainerName}}}},
		"a plan in a runtime": {Spec: corev1.PodSpec{InitContainers: []corev1.Container{{Name: gpumodel.LinkerContainerName}}, Containers: []corev1.Container{{Name: "vllm", Env: []corev1.EnvVar{{Name: PlanEnv, Value: value}}}}}},
	} {
		_, found, err := PlanOf(other)
		require.NoError(t, err, name)
		require.False(t, found, name)
	}
}

func TestPlanIsChecked(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Plan)
		err    string
	}{
		{name: "version", mutate: func(plan *Plan) { plan.Version = 7 }, err: "unsupported capture plan version 7"},
		{name: "target image", mutate: func(plan *Plan) { plan.TargetImage = "" }, err: "targetImage is required"},
		{name: "cache paths", mutate: func(plan *Plan) { plan.CachePaths = nil }, err: "cachePaths is required"},
		{name: "a volume for each cache path", mutate: func(plan *Plan) { plan.Volumes = nil }, err: "volumes must name the volume of each cache path"},
		{name: "volume name", mutate: func(plan *Plan) { plan.Volumes[0].Name = "" }, err: "volumes[0].name is required"},
		{name: "a folder inside the volume", mutate: func(plan *Plan) { plan.Volumes[0].SubPath = "../etc" }, err: "volumes[0].subPath must be a relative path inside the volume"},
		{name: "an absolute folder", mutate: func(plan *Plan) { plan.Volumes[0].SubPath = "/etc" }, err: "volumes[0].subPath must be a relative path inside the volume"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := testPlan()
			plan.Volumes = append([]Volume(nil), plan.Volumes...)
			test.mutate(&plan)
			_, err := MarshalPlan(plan)
			require.EqualError(t, err, "capture plan: "+test.err)
		})
	}
	_, err := ParsePlan(`{"version":1,`)
	require.Error(t, err)
}
