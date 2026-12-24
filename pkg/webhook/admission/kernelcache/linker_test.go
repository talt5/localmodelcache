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

package kernelcache

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/cpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

// testCPU is the CPU of the nodes of the linker tests, unless a test gives another cpuinfo.
const testCPU = "AMD EPYC 7R32"

// cpuInfo writes a file like /proc/cpuinfo.
func cpuInfo(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cpuinfo")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// The caches of the decision tests have one small file, which any cp copies the same way, but the
// options of the script need GNU cp and find.
// The tests that run the script need GNU tools, so they are skipped on macOS. A script that does not
// parse must fail everywhere: it would keep every Pod with a kernel cache from starting.
func TestKernelCacheLinkerScriptParses(t *testing.T) {
	for _, shell := range []string{"sh", "bash", "dash"} {
		t.Run(shell, func(t *testing.T) {
			if _, err := exec.LookPath(shell); err != nil {
				t.Skip("no " + shell)
			}
			output, err := exec.CommandContext(t.Context(), shell, "-n", "-c", kernelCacheLinkerScript).CombinedOutput() //nolint:gosec // the shells are the ones above
			require.NoError(t, err, string(output))
		})
	}
}

func requireGNUTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"cp", "find"} {
		if output, err := exec.CommandContext(t.Context(), tool, "--version").CombinedOutput(); err != nil || !strings.Contains(string(output), "GNU") { //nolint:gosec // the tools are the two above
			t.Skip("the linker image has GNU " + tool)
		}
	}
}

// fakeGPU is what the NVIDIA driver shows of one GPU.
type fakeGPU struct {
	model    string
	excluded bool
	// slices is the number of MIG instances on the GPU.
	slices int
	// unreadable leaves out the file with the model.
	unreadable bool
}

// driverRoot makes a folder like /proc/driver/nvidia. Without GPUs it does not exist, as on a
// node without the driver.
func driverRoot(t *testing.T, gpus []fakeGPU) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "nvidia")
	for index, gpu := range gpus {
		folder := filepath.Join(root, "gpus", fmt.Sprintf("0000:0%d:00.0", index))
		require.NoError(t, os.MkdirAll(folder, 0o750))
		if !gpu.unreadable {
			excluded := "No"
			if gpu.excluded {
				excluded = "Yes"
			}
			require.NoError(t, os.WriteFile(filepath.Join(folder, "information"), fmt.Appendf(nil,
				"Model: \t\t %s\nIRQ:   \t\t 11\nGPU UUID: \t GPU-1\nBus Type: \t PCIe\nGPU Excluded:\t %s\n", gpu.model, excluded), 0o600))
		}
		mig := filepath.Join(root, "capabilities", fmt.Sprintf("gpu%d", index), "mig")
		require.NoError(t, os.MkdirAll(mig, 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(mig, "config"), nil, 0o600))
		for slice := range gpu.slices {
			require.NoError(t, os.MkdirAll(filepath.Join(mig, fmt.Sprintf("gi%d", slice+1)), 0o750))
		}
	}
	return root
}

// runLinker runs the script as the linker does, and returns the decision that it left for the
// controller and the sidecar.
func runLinker(t *testing.T, root string, env []string, args ...string) gpumodel.Decision {
	t.Helper()
	return runLinkerIn(t, "/bin/sh", root, env, args...)
}

func runLinkerIn(t *testing.T, shell, root string, env []string, args ...string) gpumodel.Decision {
	t.Helper()
	output := t.TempDir()
	terminationLog, decisionFile := filepath.Join(output, "termination-log"), filepath.Join(output, "decision.json")
	command := exec.CommandContext(t.Context(), shell, append([]string{"-c", kernelCacheLinkerScript, kernelCacheLinkerName}, args...)...) // #nosec G204 -- fixed script
	command.Env = append(os.Environ(), linkerDriverRootEnv+"="+root, linkerTerminationLogEnv+"="+terminationLog, linkerDecisionFileEnv+"="+decisionFile)
	command.Env = append(command.Env, linkerCPUInfoEnv+"="+cpuInfo(t, "processor\t: 0\nmodel name\t: "+testCPU+"\n"))
	command.Env = append(command.Env, env...)
	logs, err := command.CombinedOutput()
	require.NoError(t, err, string(logs))

	message, err := os.ReadFile(terminationLog) // #nosec G304 -- test directory
	require.NoError(t, err)
	shared, err := os.ReadFile(decisionFile) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.Equal(t, string(message), string(shared))
	var decision gpumodel.Decision
	require.NoError(t, json.Unmarshal(message, &decision), string(message))
	return decision
}

// The linker loads a cache only on the GPU model that the cache was made for, and the Pod starts
// in every other case.
func TestKernelCacheLinkerLoadsOnlyTheCacheOfTheGPU(t *testing.T) {
	requireGNUTools(t)
	const (
		t4    = "Tesla T4"
		l4    = "NVIDIA L4"
		a100  = "NVIDIA A100-SXM4-80GB"
		slice = a100 + " MIG 1g.10gb"
	)
	requested := []string{linkerGPURequestedEnv + "=true"}
	requestedSlice := append([]string{linkerMIGProfileEnv + "=1g.10gb"}, requested...)
	tests := []struct {
		name string
		gpus []fakeGPU
		env  []string
		// caches are the GPU models of the mounted caches.
		caches []string
		want   gpumodel.Decision
		// wantCache is the model of the cache that is loaded.
		wantCache *string
		message   string
	}{
		{name: "cache of the GPU", gpus: []fakeGPU{{model: t4}}, env: requested, caches: []string{t4}, wantCache: new(t4), want: gpumodel.Decision{GPUModel: t4, Identified: true}},
		{name: "cache of another GPU", gpus: []fakeGPU{{model: l4}}, env: requested, caches: []string{t4}, want: gpumodel.Decision{GPUModel: l4, Identified: true}, message: "no kernel cache for NVIDIA L4; the mounted caches are for Tesla T4"},
		{name: "the right one of several caches", gpus: []fakeGPU{{model: l4}}, env: requested, caches: []string{t4, l4, a100}, wantCache: new(l4), want: gpumodel.Decision{GPUModel: l4, Identified: true}},
		{name: "several caches of other GPUs", gpus: []fakeGPU{{model: l4}}, env: requested, caches: []string{t4, a100}, want: gpumodel.Decision{GPUModel: l4, Identified: true}, message: "no kernel cache for NVIDIA L4; the mounted caches are for Tesla T4, NVIDIA A100-SXM4-80GB"},
		{name: "cache that names no GPU", gpus: []fakeGPU{{model: t4}}, env: requested, caches: []string{""}, want: gpumodel.Decision{GPUModel: t4, Identified: true}, message: "no kernel cache for Tesla T4; the mounted caches are for the CPU " + testCPU},
		{name: "capture only", gpus: []fakeGPU{{model: t4}}, env: requested, want: gpumodel.Decision{GPUModel: t4, Identified: true}},
		{name: "several equal GPUs", gpus: []fakeGPU{{model: t4}, {model: t4}}, env: requested, caches: []string{t4}, wantCache: new(t4), want: gpumodel.Decision{GPUModel: t4, Identified: true}},
		{name: "several GPU models", gpus: []fakeGPU{{model: t4}, {model: l4}}, env: requested, caches: []string{t4, l4}, message: "several GPU models"},
		{name: "another model that the driver excludes", gpus: []fakeGPU{{model: t4}, {model: l4, excluded: true}}, env: requested, caches: []string{t4}, wantCache: new(t4), want: gpumodel.Decision{GPUModel: t4, Identified: true}},
		{name: "GPU without a name", gpus: []fakeGPU{{model: "Unknown"}}, env: requested, caches: []string{"Unknown", ""}, message: "does not name the GPU"},
		{name: "GPU without a file", gpus: []fakeGPU{{unreadable: true}}, env: requested, caches: []string{t4, ""}, message: "does not name the GPU"},
		{name: "name that breaks the decision", gpus: []fakeGPU{{model: `A"B\\C`}}, env: requested, caches: []string{t4}, message: "does not name the GPU"},
		{name: "extra spaces in the name", gpus: []fakeGPU{{model: " Tesla \t T4 "}}, env: requested, caches: []string{t4}, wantCache: new(t4), want: gpumodel.Decision{GPUModel: t4, Identified: true}},

		{name: "node without the driver", caches: []string{""}, wantCache: new(""), want: gpumodel.Decision{CPUModel: testCPU, Identified: true}},
		{name: "GPU cache on a node without the driver", caches: []string{t4}, want: gpumodel.Decision{CPUModel: testCPU, Identified: true}, message: "no kernel cache for the CPU " + testCPU + "; the mounted caches are for Tesla T4"},
		{name: "GPU requested and no driver", env: requested, caches: []string{"", t4}, message: "requests an NVIDIA GPU"},
		// torch sees no GPU there, but a cache that does not fit is worse than none.
		{name: "Pod without a GPU on a GPU node", gpus: []fakeGPU{{model: t4}}, caches: []string{""}, want: gpumodel.Decision{GPUModel: t4, Identified: true}, message: "no kernel cache for Tesla T4; the mounted caches are for the CPU " + testCPU},

		{name: "MIG slice", gpus: []fakeGPU{{model: a100, slices: 7}}, env: requestedSlice, caches: []string{a100, slice}, wantCache: new(slice), want: gpumodel.Decision{GPUModel: slice, Identified: true}},
		{name: "cache of the whole GPU on a slice", gpus: []fakeGPU{{model: a100, slices: 7}}, env: requestedSlice, caches: []string{a100}, want: gpumodel.Decision{GPUModel: slice, Identified: true}, message: "no kernel cache for " + slice + "; the mounted caches are for " + a100},
		{name: "slice without its profile", gpus: []fakeGPU{{model: a100, slices: 7}}, env: requested, caches: []string{a100, slice}, message: "MIG slice"},
		{name: "whole GPU next to a sliced one", gpus: []fakeGPU{{model: a100, slices: 7}, {model: a100}}, env: requested, caches: []string{a100}, wantCache: new(a100), want: gpumodel.Decision{GPUModel: a100, Identified: true}},
		{name: "slice requested and no driver", env: requestedSlice, caches: []string{slice}, message: "requests an NVIDIA GPU"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "cache")
			var args []string
			for index, model := range test.caches {
				source := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(source, "kernel"), []byte("made for "+model), 0o600))
				// The caches made without a GPU were made on the test's CPU.
				args = append(args, model, gpumodel.TargetOf(model, testCPU).CPUModel, fmt.Sprintf("team/cache-%d", index), source, target)
				if test.wantCache != nil && model == *test.wantCache {
					test.want.KernelCache = fmt.Sprintf("team/cache-%d", index)
				}
			}
			root := driverRoot(t, test.gpus)
			decision := runLinker(t, root, test.env, args...)
			require.Contains(t, decision.Message, test.message)
			require.Equal(t, test.message == "", decision.Message == "", decision.Message)
			decision.Message = ""
			require.Equal(t, test.want, decision)
			if test.wantCache == nil {
				require.NoDirExists(t, target, "nothing of a cache that does not fit is loaded")
			} else {
				content, err := os.ReadFile(filepath.Join(target, "kernel")) // #nosec G304 -- test directory
				require.NoError(t, err)
				require.Equal(t, "made for "+*test.wantCache, string(content))
			}

			// The node agent reads the same files in Go.
			models, err := gpumodel.Detect(root)
			require.NoError(t, err)
			model, known := gpumodel.OfNode(models)
			if decision.Identified {
				require.True(t, known)
				profile := ""
				if strings.Contains(decision.GPUModel, " MIG ") {
					profile = "1g.10gb"
				}
				require.Equal(t, decision.GPUModel, gpumodel.WithProfile(model, profile))
			}
		})
	}
}

// On a node without an NVIDIA GPU the linker loads a cache only on the CPU model that the cache was
// made on: compiled CPU kernels crash on a CPU that lacks one of their instructions.
func TestKernelCacheLinkerLoadsOnlyTheCacheOfTheCPU(t *testing.T) {
	requireGNUTools(t)
	const (
		xeon  = "Intel(R) Xeon(R) Platinum 8488C"
		arm64 = "implementer 0x41 part 0xd0c"
		t4    = "Tesla T4"
	)
	amd := "processor\t: 0\nmodel name\t: " + testCPU + "\n\nprocessor\t: 1\nmodel name\t: " + testCPU + "\n"
	type cache struct{ gpu, cpu string }
	tests := []struct {
		name    string
		cpuInfo string
		gpus    []fakeGPU
		caches  []cache
		// wantCache is the index of the cache that is loaded.
		wantCache *int
		want      gpumodel.Decision
		message   string
	}{
		{name: "cache of the CPU", cpuInfo: amd, caches: []cache{{cpu: testCPU}}, wantCache: new(0), want: gpumodel.Decision{CPUModel: testCPU, Identified: true}},
		{name: "cache of another CPU", cpuInfo: amd, caches: []cache{{cpu: xeon}}, want: gpumodel.Decision{CPUModel: testCPU, Identified: true}, message: "no kernel cache for the CPU " + testCPU + "; the mounted caches are for the CPU " + xeon},
		{name: "the right one of several caches", cpuInfo: amd, caches: []cache{{cpu: xeon}, {cpu: testCPU}, {gpu: t4}}, wantCache: new(1), want: gpumodel.Decision{CPUModel: testCPU, Identified: true}},
		{name: "cache that names no CPU", cpuInfo: amd, caches: []cache{{}}, want: gpumodel.Decision{CPUModel: testCPU, Identified: true}, message: "no kernel cache for the CPU " + testCPU + "; the mounted caches are for a CPU that they do not name"},
		{name: "arm64", cpuInfo: "processor\t: 0\nCPU implementer\t: 0x41\nCPU architecture: 8\nCPU part\t: 0xd0c\n", caches: []cache{{cpu: arm64}}, wantCache: new(0), want: gpumodel.Decision{CPUModel: arm64, Identified: true}},
		{name: "extra spaces in the name", cpuInfo: "model name\t:  AMD   EPYC 7R32 \n", caches: []cache{{cpu: testCPU}}, wantCache: new(0), want: gpumodel.Decision{CPUModel: testCPU, Identified: true}},
		{name: "several CPU models", cpuInfo: "CPU implementer\t: 0x41\nCPU part\t: 0xd05\n\nCPU implementer\t: 0x41\nCPU part\t: 0xd0b\n", caches: []cache{{cpu: "implementer 0x41 part 0xd05"}}, message: "several CPU models"},
		{name: "CPU without a name", cpuInfo: "processor\t: 0\nmodel name\t:\n", caches: []cache{{}}, message: "does not name the CPU"},
		{name: "name that breaks the decision", cpuInfo: "model name\t: A\"B\\C\n", caches: []cache{{cpu: `A"B\C`}}, message: "does not name the CPU"},
		{name: "no cpuinfo", caches: []cache{{cpu: testCPU}}, message: "cannot read the CPU model"},
		// A GPU cache runs on its GPU whatever the CPU next to it, and a GPU node has no CPU model.
		{name: "GPU cache on another CPU", cpuInfo: "model name\t: " + xeon + "\n", gpus: []fakeGPU{{model: t4}}, caches: []cache{{gpu: t4}}, wantCache: new(0), want: gpumodel.Decision{GPUModel: t4, Identified: true}},
		{name: "CPU cache on a GPU node", cpuInfo: amd, gpus: []fakeGPU{{model: t4}}, caches: []cache{{cpu: testCPU}}, want: gpumodel.Decision{GPUModel: t4, Identified: true}, message: "no kernel cache for Tesla T4; the mounted caches are for the CPU " + testCPU},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "cache")
			var args []string
			for index, made := range test.caches {
				source := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(source, "kernel"), []byte(fmt.Sprintf("cache %d", index)), 0o600))
				args = append(args, made.gpu, made.cpu, fmt.Sprintf("team/cache-%d", index), source, target)
			}
			if test.wantCache != nil {
				test.want.KernelCache = fmt.Sprintf("team/cache-%d", *test.wantCache)
			}
			path := filepath.Join(t.TempDir(), "missing")
			if test.cpuInfo != "" {
				path = cpuInfo(t, test.cpuInfo)
			}
			decision := runLinker(t, driverRoot(t, test.gpus), []string{linkerCPUInfoEnv + "=" + path}, args...)
			require.Contains(t, decision.Message, test.message)
			require.Equal(t, test.message == "", decision.Message == "", decision.Message)
			decision.Message = ""
			require.Equal(t, test.want, decision)
			if test.wantCache == nil {
				require.NoDirExists(t, target, "nothing of a cache that does not fit is loaded")
			} else {
				content, err := os.ReadFile(filepath.Join(target, "kernel")) // #nosec G304 -- test directory
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("cache %d", *test.wantCache), string(content))
			}

			// The node agent reads the same file in Go.
			if test.gpus == nil {
				models, _ := cpumodel.Detect(path)
				model, known := cpumodel.OfNode(models)
				require.Equal(t, decision.Identified, known, models)
				require.Equal(t, decision.CPUModel, model)
			}
		})
	}
}

// A cache whose image lacks a folder does not stop the Pod, and the Pod's event says why.
func TestKernelCacheLinkerReportsAMissingFolder(t *testing.T) {
	requireGNUTools(t)
	missing := filepath.Join(t.TempDir(), "io.vllm.cache")
	decision := runLinker(t, driverRoot(t, nil), nil, "", testCPU, "team/cache", missing, filepath.Join(t.TempDir(), "cache"))
	require.Equal(t, gpumodel.Decision{CPUModel: testCPU, Identified: true, Message: "the image of kernel cache team/cache has no " + missing}, decision)
}

// A linker that fails would keep the Pod from starting. The Pod starts without the cache instead, and
// finds nothing of a cache that was linked in part: the runtime may trust an index that names files
// which are missing.
func TestKernelCacheLinkerNeverFails(t *testing.T) {
	const failedLink = "the linker could not link kernel cache team/cache, such as on a full disk; its log says why"
	for name, test := range map[string]struct {
		// cp replaces the program of the linker image.
		cp       string
		target   string
		args     func([]string) []string
		decision gpumodel.Decision
	}{
		"the disk is full while it links": {
			cp:       `for last; do :; done; mkdir -p "$last/torch"; ln -s /nowhere "$last/torch/index"; echo "No space left on device" >&2; exit 1`,
			decision: gpumodel.Decision{CPUModel: testCPU, Identified: true, Message: failedLink},
		},
		"the disk is full while it copies": {
			cp:       `case "$*" in *--parents*) echo "No space left on device" >&2; exit 1 ;; esac; mkdir -p cache/torch; for last; do :; done; ln -s /nowhere "$last/index"`,
			decision: gpumodel.Decision{CPUModel: testCPU, Identified: true, Message: failedLink},
		},
		"the folder of the runtime is a file": {
			target:   "file/cache",
			decision: gpumodel.Decision{CPUModel: testCPU, Identified: true, Message: failedLink},
		},
		"an error that nobody thought of": {
			args:     func(args []string) []string { return args[:4] },
			decision: gpumodel.Decision{Message: "the linker failed; its log says why"},
		},
	} {
		for _, shell := range []string{"sh", "bash", "dash"} {
			t.Run(name+"/"+shell, func(t *testing.T) {
				if _, err := exec.LookPath(shell); err != nil {
					t.Skip("no " + shell)
				}
				folder := t.TempDir()
				require.NoError(t, os.WriteFile(filepath.Join(folder, "file"), nil, 0o600))
				source, tools := filepath.Join(folder, "source"), filepath.Join(folder, "tools")
				require.NoError(t, os.MkdirAll(source, 0o750))
				require.NoError(t, os.MkdirAll(tools, 0o750))
				require.NoError(t, os.WriteFile(filepath.Join(source, "index"), []byte("captured"), 0o600))
				if test.cp != "" {
					require.NoError(t, os.WriteFile(filepath.Join(tools, "cp"), []byte("#!/bin/sh\n"+test.cp+"\n"), 0o700)) // #nosec G306 -- a program
				}
				target := filepath.Join(folder, "cache")
				if test.target != "" {
					target = filepath.Join(folder, test.target)
				}
				args := []string{"", testCPU, "team/cache", source, target}
				if test.args != nil {
					args = test.args(args)
				}
				decision := runLinkerIn(t, shell, driverRoot(t, nil), []string{"PATH=" + tools + ":" + os.Getenv("PATH")}, args...)
				require.Equal(t, test.decision, decision)
				left, err := os.ReadDir(target)
				if err == nil {
					require.Empty(t, left)
				}
			})
		}
	}
}

func TestNewLinkerKnowsWhatThePodRequests(t *testing.T) {
	tests := map[string]struct {
		resource corev1.ResourceName
		want     []corev1.EnvVar
	}{
		"no GPU":    {resource: corev1.ResourceCPU},
		"AMD GPU":   {resource: "amd.com/gpu"},
		"whole GPU": {resource: "nvidia.com/gpu", want: []corev1.EnvVar{{Name: linkerGPURequestedEnv, Value: "true"}}},
		"MIG slice": {resource: "nvidia.com/mig-1g.10gb", want: []corev1.EnvVar{{Name: linkerGPURequestedEnv, Value: "true"}, {Name: linkerMIGProfileEnv, Value: "1g.10gb"}}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			runtime := &corev1.Container{Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{test.resource: resource.MustParse("1")}}}
			linker := newLinker(runtime, &kernelcacheconfig.KernelCacheConfig{})
			require.Equal(t, test.want, linker.Env)
			// The scheduler must place the Pod as if the linker were not there: it asks for no GPU.
			for _, list := range []corev1.ResourceList{linker.Resources.Requests, linker.Resources.Limits} {
				for name := range list {
					require.Contains(t, []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage}, name)
				}
			}
		})
	}
}

// The requests of a Pod are the larger of its init containers' and the sum of its containers'.
// A linker that asks for what the runtime asks for changes neither them, which the scheduler and
// ResourceQuotas count, nor the Pod's QoS class, and it passes every LimitRange that the runtime
// passes.
func TestLinkerTakesTheResourcesOfTheRuntime(t *testing.T) {
	runtime := &corev1.Container{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("4"),
			corev1.ResourceMemory:           resource.MustParse("16Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
			"nvidia.com/gpu":                resource.MustParse("1"),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceMemory: resource.MustParse("16Gi"),
			"nvidia.com/gpu":      resource.MustParse("1"),
		},
	}}
	linker := newLinker(runtime, &kernelcacheconfig.KernelCacheConfig{})
	require.Equal(t, corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:              resource.MustParse("4"),
			corev1.ResourceMemory:           resource.MustParse("16Gi"),
			corev1.ResourceEphemeralStorage: resource.MustParse("10Gi"),
		},
		Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("16Gi")},
	}, linker.Resources)
	runtime.Resources.Requests[corev1.ResourceCPU] = resource.MustParse("1")
	require.Equal(t, resource.MustParse("4"), linker.Resources.Requests[corev1.ResourceCPU], "the linker has a copy")

	require.Equal(t, corev1.ResourceRequirements{}, newLinker(&corev1.Container{}, &kernelcacheconfig.KernelCacheConfig{}).Resources,
		"a runtime without resources is best effort, and so is its linker")
}

// A node reboot runs the init containers again, over the links of the first run.
func TestKernelCacheLinkerCanRunAgain(t *testing.T) {
	requireGNUTools(t)
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "torch", "rank_0"), 0o750))
	model := append([]byte("captured"), make([]byte, 2<<20)...)
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch", "rank_0", "model"), model, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "torch", "rank_0", "index"), []byte("captured"), 0o400))
	link := func() {
		t.Helper()
		require.Equal(t, "team/cache", runLinker(t, driverRoot(t, nil), nil, "", testCPU, "team/cache", source, target).KernelCache)
	}
	link()
	// What the runtime adds stays.
	require.NoError(t, os.WriteFile(filepath.Join(target, "torch", "new"), []byte("compiled"), 0o600))
	link()

	content, err := os.ReadFile(filepath.Join(target, "torch", "rank_0", "model")) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.Equal(t, model, content)
	destination, err := os.Readlink(filepath.Join(target, "torch", "rank_0", "model"))
	require.NoError(t, err, "large cache files stay linked")
	require.Equal(t, filepath.Join(source, "torch", "rank_0", "model"), filepath.Clean(destination))
	require.FileExists(t, filepath.Join(target, "torch", "new"))
	requireWritableCopy(t, filepath.Join(target, "torch", "rank_0", "index"))
}

// requireWritableCopy checks that a small cache file is a copy that the runtime can rewrite in
// place, as vLLM does with the index of its compiled graphs.
func requireWritableCopy(t *testing.T, path string) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "small cache files are copied")
	content, err := os.ReadFile(path) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.Equal(t, "captured", string(content))
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0) // #nosec G304 -- test directory
	require.NoError(t, err, "the runtime can rewrite small cache files")
	require.NoError(t, file.Close())
}

// SQLite updates the database of cuTile's kernels at each lookup, and vLLM and SGLang write the index of
// their compiled graphs again when they compile another one. A link into the read-only image volume
// refuses both, so the runtime gets a copy of those files, whatever their size.
func TestKernelCacheLinkerCopiesWhatRuntimesRewrite(t *testing.T) {
	requireGNUTools(t)
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	content := append([]byte("captured"), make([]byte, 2<<20)...)
	rewritten := []string{
		filepath.Join("cutile", "cache.db"),
		filepath.Join("cutile", "cache.db-wal"),
		filepath.Join("torch_compile_cache", "rank_0_0", "vllm_compile_cache.py"),
		filepath.Join("sglang", "torch_compile_cache", "rank_0_0", "sglang_compile_cache.py"),
	}
	kernel := filepath.Join("cutile", "kernel.so")
	for _, name := range append([]string{kernel}, rewritten...) {
		require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(source, name)), 0o750))
		require.NoError(t, os.WriteFile(filepath.Join(source, name), content, 0o400))
	}
	require.Equal(t, "team/cache", runLinker(t, driverRoot(t, nil), nil, "", testCPU, "team/cache", source, target).KernelCache)

	for _, name := range rewritten {
		path := filepath.Join(target, name)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), name)
		file, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- test directory
		require.NoError(t, err)
		require.NoError(t, file.Close())
	}
	_, err := os.Readlink(filepath.Join(target, kernel))
	require.NoError(t, err, "other large files stay linked")
}

// FlashInfer runs ninja in the folder of each module at every start. Ninja compiles again when the dates
// differ from those that it recorded, and FlashInfer names what it builds by the paths that links lead
// to, which are in the read-only image volume. So everything next to a build.ninja is a copy with the
// date that it was captured with.
func TestKernelCacheLinkerCopiesNinjaBuilds(t *testing.T) {
	requireGNUTools(t)
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	module := filepath.Join("flashinfer", "cached_ops", "module")
	content := append([]byte("captured"), make([]byte, 2<<20)...)
	built := time.Date(2026, 12, 23, 20, 47, 4, 939817162, time.UTC)
	write := func(name string, content []byte) {
		t.Helper()
		path := filepath.Join(source, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, content, 0o400))
		require.NoError(t, os.Chtimes(path, time.Time{}, built))
	}
	names := []string{"build.ninja", ".ninja_log", ".ninja_deps", "module.cuda.o", "module.so"}
	for _, name := range names[:2] {
		write(filepath.Join(module, name), []byte("captured"))
	}
	for _, name := range names[2:] {
		write(filepath.Join(module, name), content)
	}
	write(filepath.Join("flashinfer", "cached_ops", "large"), content)
	require.Equal(t, "team/cache", runLinker(t, driverRoot(t, nil), nil, "", testCPU, "team/cache", source, target).KernelCache)

	for _, name := range names {
		path := filepath.Join(target, module, name)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.True(t, info.Mode().IsRegular(), "%s is a copy", name)
		require.True(t, built.Equal(info.ModTime()), "%s has the date %s", name, info.ModTime())
		file, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- test directory
		require.NoError(t, err, "ninja can write %s", name)
		require.NoError(t, file.Close())
	}
	_, err := os.Readlink(filepath.Join(target, "flashinfer", "cached_ops", "large"))
	require.NoError(t, err, "the files of other folders stay linked")
}

// Inductor opens the lock files it captured for writing. Links to them would point into the
// read-only image volume and fail with EROFS, so the linker leaves them out.
func TestKernelCacheLinkerSkipsLockFiles(t *testing.T) {
	requireGNUTools(t)
	source, target := t.TempDir(), filepath.Join(t.TempDir(), "cache")
	require.NoError(t, os.MkdirAll(filepath.Join(source, "inductor", "locks"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(source, "inductor", "locks", "kernel.lock"), nil, 0o400))
	require.NoError(t, os.WriteFile(filepath.Join(source, "inductor", "kernel.py"), []byte("captured"), 0o400))
	link := func() {
		t.Helper()
		require.Equal(t, "team/cache", runLinker(t, driverRoot(t, nil), nil, "", testCPU, "team/cache", source, target).KernelCache)
	}
	link()

	require.NoFileExists(t, filepath.Join(target, "inductor", "locks", "kernel.lock"))
	require.DirExists(t, filepath.Join(target, "inductor", "locks"))
	requireWritableCopy(t, filepath.Join(target, "inductor", "kernel.py"))
	lock, err := os.OpenFile(filepath.Join(target, "inductor", "locks", "kernel.lock"), os.O_RDWR|os.O_CREATE, 0o600) // #nosec G304 -- test directory
	require.NoError(t, err)
	require.NoError(t, lock.Close())

	// A node reboot runs the linker again. Lock files are made on demand, so it may drop the
	// runtime's own, but it never leaves a link into the source.
	link()
	_, err = os.Readlink(filepath.Join(target, "inductor", "locks", "kernel.lock"))
	require.Error(t, err)
}
