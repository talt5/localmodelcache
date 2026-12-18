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
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	epyc = "AMD EPYC 7R32"
	xeon = "Intel(R) Xeon(R) Platinum 8488C"
)

func TestTargetOf(t *testing.T) {
	// A GPU cache runs on its GPU whatever the CPU next to it.
	require.Equal(t, Target{GPUModel: "NVIDIA L4"}, TargetOf("NVIDIA L4", xeon))
	require.Equal(t, Target{CPUModel: xeon}, TargetOf("", xeon))
	require.Equal(t, Target{}, TargetOf("", ""))
}

func TestTargetNames(t *testing.T) {
	require.Equal(t, "NVIDIA L4", Target{GPUModel: "NVIDIA L4"}.Name())
	require.Equal(t, epyc, Target{CPUModel: epyc}.Name())
	require.Empty(t, Target{}.Name())
	require.Equal(t, "NVIDIA L4", Target{GPUModel: "NVIDIA L4"}.String())
	require.Equal(t, "the CPU AMD EPYC 7R32", Target{CPUModel: epyc}.String())
	require.Equal(t, "nodes without an NVIDIA GPU", Target{}.String())
}

func TestTargetFitsNode(t *testing.T) {
	for name, test := range map[string]struct {
		target   Target
		gpus     []string
		cpus     []string
		wantFits bool
	}{
		"a GPU cache on its GPU":                {target: Target{GPUModel: "NVIDIA L4"}, gpus: []string{"NVIDIA L4"}, cpus: []string{epyc}, wantFits: true},
		"a GPU cache on another CPU":            {target: Target{GPUModel: "NVIDIA L4"}, gpus: []string{"NVIDIA L4"}, cpus: []string{xeon}, wantFits: true},
		"a GPU cache on another GPU":            {target: Target{GPUModel: "NVIDIA L4"}, gpus: []string{"Tesla T4"}, cpus: []string{epyc}},
		"a CPU cache on its CPU":                {target: Target{CPUModel: epyc}, cpus: []string{epyc}, wantFits: true},
		"a CPU cache on another CPU":            {target: Target{CPUModel: xeon}, cpus: []string{epyc}},
		"a CPU cache on a GPU node":             {target: Target{CPUModel: epyc}, gpus: []string{"NVIDIA L4"}, cpus: []string{epyc}},
		"a CPU cache without its CPU":           {target: Target{}, cpus: []string{epyc}},
		"a CPU cache on a node of several CPUs": {target: Target{CPUModel: epyc}, cpus: []string{epyc, xeon}},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.wantFits, test.target.FitsNode(test.gpus, test.cpus))
		})
	}
}
