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

package gpumodel

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"
)

// information is the file as the driver writes it.
func information(model, excluded string) string {
	return "Model: \t\t " + model + "\nIRQ:   \t\t 24\nGPU UUID: \t GPU-9f1c\nVideo BIOS: \t 90.04.a7.00.01\n" +
		"Bus Type: \t PCIe\nDMA Size: \t 47 bits\nBus Location: \t 0000:00:04.0\nGPU Excluded:\t " + excluded + "\n"
}

func TestDetect(t *testing.T) {
	for _, test := range []struct {
		name string
		gpus map[string]string
		want []string
	}{
		{name: "no driver"},
		{name: "one GPU", gpus: map[string]string{"0": information("Tesla T4", "No")}, want: []string{"Tesla T4"}},
		{
			name: "equal GPUs",
			gpus: map[string]string{"0": information("NVIDIA L4", "No"), "1": information("NVIDIA L4", "No")},
			want: []string{"NVIDIA L4"},
		},
		{
			name: "different GPUs",
			gpus: map[string]string{"0": information("Tesla T4", "No"), "1": information("NVIDIA L4", "No")},
			want: []string{"NVIDIA L4", "Tesla T4"},
		},
		{
			name: "excluded GPU",
			gpus: map[string]string{"0": information("Tesla T4", "No"), "1": information("NVIDIA L4", "Yes")},
			want: []string{"Tesla T4"},
		},
		{name: "spaces", gpus: map[string]string{"0": "Model: \t  NVIDIA  L4 \n"}, want: []string{"NVIDIA L4"}},
		{name: "no name", gpus: map[string]string{"0": "IRQ: 24\n"}, want: []string{Unknown}},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			for id, content := range test.gpus {
				folder := filepath.Join(root, "gpus", "0000:00:0"+id+".0")
				require.NoError(t, os.MkdirAll(folder, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(folder, "information"), []byte(content), 0o600))
			}
			got, err := Detect(root)
			require.NoError(t, err)
			require.Equal(t, test.want, got)
		})
	}
}

func TestFitsNode(t *testing.T) {
	for _, test := range []struct {
		name  string
		cache string
		node  []string
		want  bool
	}{
		{"same model", "Tesla T4", []string{"Tesla T4"}, true},
		{"other model", "Tesla T4", []string{"NVIDIA L4"}, false},
		{"MIG slice of the node's GPU", "NVIDIA A100-SXM4-80GB MIG 1g.10gb", []string{"NVIDIA A100-SXM4-80GB"}, true},
		{"MIG slice of another GPU", "NVIDIA A100-SXM4-80GB MIG 1g.10gb", []string{"NVIDIA H100 80GB HBM3"}, false},
		{"no GPU on either side", "", nil, true},
		{"cache without a model on a GPU node", "", []string{"Tesla T4"}, false},
		{"cache of a GPU on a node without one", "Tesla T4", nil, false},
		{"node with several models", "Tesla T4", []string{"NVIDIA L4", "Tesla T4"}, false},
		{"cache without a model on a node with several", "", []string{"NVIDIA L4", "Tesla T4"}, false},
		{"node with a GPU that the driver does not know", Unknown, []string{Unknown}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, FitsNode(test.cache, test.node))
		})
	}
}

func TestRequestOf(t *testing.T) {
	for _, test := range []struct {
		name      string
		resources corev1.ResourceList
		want      Request
	}{
		{"none", nil, Request{}},
		{"CPU only", corev1.ResourceList{"cpu": resource.MustParse("1")}, Request{}},
		{"GPU", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("2")}, Request{NVIDIA: true}},
		{"zero GPUs", corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("0")}, Request{}},
		{"MIG", corev1.ResourceList{"nvidia.com/mig-1g.10gb": resource.MustParse("1")}, Request{NVIDIA: true, MIGProfile: "1g.10gb"}},
		{
			"two MIG profiles",
			corev1.ResourceList{"nvidia.com/mig-2g.20gb": resource.MustParse("1"), "nvidia.com/mig-1g.10gb": resource.MustParse("1")},
			Request{NVIDIA: true, MIGProfile: "1g.10gb+2g.20gb"},
		},
		{"AMD", corev1.ResourceList{"amd.com/gpu": resource.MustParse("1")}, Request{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			require.Equal(t, test.want, RequestOf(&corev1.Container{Resources: corev1.ResourceRequirements{Limits: test.resources}}))
		})
	}
}

func TestSlug(t *testing.T) {
	for model, want := range map[string]string{
		"":                      "",
		"Tesla T4":              "tesla-t4",
		"NVIDIA L4":             "l4",
		"NVIDIA A100-SXM4-80GB": "a100-sxm4-80gb",
		"NVIDIA H100 80GB HBM3": "h100-80gb-hbm3",
	} {
		require.Equal(t, want, Slug(model))
	}

	// Long names are cut, and stay apart.
	seen := map[string]string{}
	for _, model := range []string{
		"NVIDIA A100-SXM4-80GB MIG 1g.10gb",
		"NVIDIA A100-SXM4-80GB MIG 2g.20gb",
		"NVIDIA RTX PRO 6000 Blackwell Server Edition",
		"NVIDIA RTX PRO 6000 Blackwell Max-Q Workstation Edition",
	} {
		slug := Slug(model)
		require.LessOrEqual(t, len(slug), maxSlugLength, model)
		require.Empty(t, validation.IsDNS1123Label(slug), model)
		require.NotContains(t, seen, slug, "%s and %s share a slug", model, seen[slug])
		seen[slug] = model
	}
}

func TestDecisionOf(t *testing.T) {
	terminated := func(code int32, message string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}
	}
	for _, test := range []struct {
		name     string
		statuses []corev1.ContainerStatus
		want     *Decision
		done     bool
	}{
		{name: "no linker", statuses: []corev1.ContainerStatus{{Name: "other", State: terminated(0, `{"gpuModel":"NVIDIA L4"}`)}}},
		{name: "running", statuses: []corev1.ContainerStatus{{Name: LinkerContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}},
		{name: "failed", statuses: []corev1.ContainerStatus{{Name: LinkerContainerName, State: terminated(1, "")}}},
		{name: "earlier release", statuses: []corev1.ContainerStatus{{Name: LinkerContainerName, State: terminated(0, "")}}, done: true},
		{
			name: "loaded",
			statuses: []corev1.ContainerStatus{{Name: LinkerContainerName, State: terminated(0,
				`{"gpuModel":"NVIDIA L4","identified":true,"kernelCache":"inference/qwen","message":""}`)}},
			want: &Decision{GPUModel: "NVIDIA L4", Identified: true, KernelCache: "inference/qwen"},
			done: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			decision, done := DecisionOf(&corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: test.statuses}})
			require.Equal(t, test.want, decision)
			require.Equal(t, test.done, done)
		})
	}
}
