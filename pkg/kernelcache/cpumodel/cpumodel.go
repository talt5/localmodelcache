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

// Package cpumodel tells which CPU model a kernel cache made without a GPU was made on, and which
// one a node has. Compiled CPU kernels use the instructions of the CPU that compiled them: torch's
// inductor builds them with -march=native, and they crash on a CPU that lacks one.
package cpumodel

import (
	"bufio"
	"os"
	"slices"
	"strings"
)

// CPUInfo is where the kernel describes the CPUs of a node. Every container reads the node's.
const CPUInfo = "/proc/cpuinfo"

// Detect returns the distinct CPU models in a cpuinfo file, sorted: the model name of each
// processor, or on arm64, whose kernel names no model, its implementer and part.
func Detect(path string) ([]string, error) {
	file, err := os.Open(path) // #nosec G304 -- the kernel's description of the CPUs
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var names, parts []string
	implementer := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		value = strings.Join(strings.Fields(value), " ")
		switch strings.TrimSpace(key) {
		case "model name":
			names = append(names, value)
		case "CPU implementer":
			implementer = value
		case "CPU part":
			parts = append(parts, "implementer "+implementer+" part "+value)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(names) == 0 {
		names = parts
	}
	slices.Sort(names)
	return slices.Compact(names), nil
}

// OfNode returns the one CPU model of a node. known is false for a node with several models or
// none, or a model that the linker cannot report.
func OfNode(models []string) (model string, known bool) {
	if len(models) != 1 || models[0] == "" || strings.ContainsAny(models[0], `"\`) {
		return "", false
	}
	return models[0], true
}

// FitsNode reports whether a cache made without a GPU on a CPU model can be of use on a node.
func FitsNode(cacheModel string, nodeModels []string) bool {
	nodeModel, known := OfNode(nodeModels)
	return known && cacheModel == nodeModel
}
