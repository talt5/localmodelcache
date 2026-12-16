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

// Package gpumodel tells which GPU model a kernel cache was made for and which one a node has.
// Compiled kernels only run on the GPU model they were compiled for, and only the node that a Pod
// runs on knows its model: the scheduler picks the node after the webhooks ran.
package gpumodel

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
)

const (
	// DriverRoot is where the NVIDIA driver describes the GPUs of a node. Every container can
	// read it, with or without a GPU. The names there are the ones that torch compares.
	DriverRoot = "/proc/driver/nvidia"
	// Unknown is the driver's name for a GPU that it does not know.
	Unknown = "Unknown"
	// ResourcePrefix starts the names of the resources that NVIDIA's device plugin offers.
	ResourcePrefix = "nvidia.com/"

	migResourcePrefix = ResourcePrefix + "mig-"
	// migSeparator joins a GPU and the profile of its MIG slice as torch does:
	// "NVIDIA A100-SXM4-80GB MIG 1g.10gb".
	migSeparator = " MIG "

	maxSlugLength = 24
)

// Detect returns the distinct models of the NVIDIA GPUs below the driver's folder, sorted. It
// returns none on a node without an NVIDIA driver.
func Detect(driverRoot string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(driverRoot, "gpus", "*", "information"))
	if err != nil {
		return nil, err
	}
	var models []string
	for _, file := range files {
		model, excluded, err := readInformation(file)
		if err != nil {
			return nil, err
		}
		if !excluded {
			models = append(models, model)
		}
	}
	slices.Sort(models)
	return slices.Compact(models), nil
}

func readInformation(name string) (model string, excluded bool, err error) {
	file, err := os.Open(name) // #nosec G304 -- a file of the NVIDIA driver
	if err != nil {
		return "", false, err
	}
	defer file.Close()

	model = Unknown
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		key, value, found := strings.Cut(scanner.Text(), ":")
		if !found {
			continue
		}
		value = strings.Join(strings.Fields(value), " ")
		switch strings.TrimSpace(key) {
		case "Model":
			if value != "" {
				model = value
			}
		case "GPU Excluded":
			excluded = value == "Yes"
		}
	}
	return model, excluded, scanner.Err()
}

// OfNode returns the one GPU model that every Pod on a node gets: none on a node without an
// NVIDIA GPU. known is false for a node with several models, where a Pod can get any of them.
func OfNode(models []string) (model string, known bool) {
	switch {
	case len(models) == 0:
		return "", true
	case len(models) == 1 && models[0] != Unknown:
		return models[0], true
	default:
		return "", false
	}
}

// FitsNode reports whether a cache made for a GPU model can be of use on a node.
func FitsNode(cacheModel string, nodeModels []string) bool {
	nodeModel, known := OfNode(nodeModels)
	card, _, _ := strings.Cut(cacheModel, migSeparator)
	return known && card == nodeModel
}

// WithProfile names the MIG slice of a GPU, or the GPU itself without a profile.
func WithProfile(model, migProfile string) string {
	if model == "" || migProfile == "" {
		return model
	}
	return model + migSeparator + migProfile
}

// Profile returns the MIG profile in a model.
func Profile(model string) string {
	_, profile, _ := strings.Cut(model, migSeparator)
	return profile
}

// Request is what the resources of a container tell about its GPU before a node is known.
type Request struct {
	// NVIDIA is true when the container asks for an NVIDIA GPU.
	NVIDIA bool
	// MIGProfile is the profile of the MIG slices it asks for, such as 1g.10gb.
	MIGProfile string
}

// RequestOf reads the GPU that a container asks for. KAI Scheduler's GPU fractions and Pods that
// share a GPU in other ways ask for none, so no request does not mean no GPU.
func RequestOf(container *corev1.Container) Request {
	request := Request{}
	profiles := map[string]struct{}{}
	for _, resources := range []corev1.ResourceList{container.Resources.Limits, container.Resources.Requests} {
		for name, quantity := range resources {
			if quantity.IsZero() || !strings.HasPrefix(string(name), ResourcePrefix) {
				continue
			}
			request.NVIDIA = true
			if profile, found := strings.CutPrefix(string(name), migResourcePrefix); found {
				profiles[profile] = struct{}{}
			}
		}
	}
	names := make([]string, 0, len(profiles))
	for profile := range profiles {
		names = append(names, profile)
	}
	slices.Sort(names)
	// Several profiles in one container match no cache, since no cache names more than one.
	request.MIGProfile = strings.Join(names, "+")
	return request
}

// Slug turns a GPU model into a part of a Kubernetes name or an image tag.
func Slug(model string) string {
	var slug strings.Builder
	for _, character := range strings.ToLower(strings.TrimPrefix(model, "NVIDIA ")) {
		switch {
		case character >= 'a' && character <= 'z', character >= '0' && character <= '9':
			slug.WriteRune(character)
		case !strings.HasSuffix(slug.String(), "-"):
			slug.WriteRune('-')
		}
	}
	result := strings.Trim(slug.String(), "-")
	if len(result) <= maxSlugLength {
		return result
	}
	digest := fmt.Sprintf("-%x", sha256.Sum256([]byte(model)))[:7]
	return strings.TrimRight(result[:maxSlugLength-len(digest)], "-") + digest
}
