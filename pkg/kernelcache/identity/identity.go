/*
Copyright 2026 The KServe Authors.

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

package identity

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

const (
	NamespaceFactor          = "namespace"
	WorkloadKindFactor       = "workloadKind"
	WorkloadNameFactor       = "workloadName"
	RuntimeImageFactor       = "runtimeImage"
	ModelURIHashFactor       = "modelURIHash"
	TensorParallelSizeFactor = "option.tensorParallelSize"
	CommandHashFactor        = "commandHash"
	ArgsHashFactor           = "argsHash"
	// RuntimeArgsHashFactor identifies the arguments that can change compiled kernels.
	RuntimeArgsHashFactor = "runtimeArgsHash"
	// RuntimeEnvHashFactor identifies the environment and user that can change them.
	RuntimeEnvHashFactor = "runtimeEnvHash"
	// GroupSizeFactor is the number of Pods of a multi-node group, such as one of a LeaderWorkerSet.
	GroupSizeFactor = "group.size"
	// GroupWorkerIndexFactor is a Pod's index in its group, 0 for the leader. Each node compiles
	// the ranks of its own index.
	GroupWorkerIndexFactor = "group.workerIndex"
	// GroupLeaderRuntimeHashFactor identifies the runtime of the group's leader, whose settings the
	// workers compile with when the leader runs them, as with Ray.
	GroupLeaderRuntimeHashFactor = "group.leaderRuntimeHash"
)

// KernelCacheIdentityFactors contains the factors used to build a KernelCache identity.
type KernelCacheIdentityFactors struct {
	Namespace            string
	WorkloadKind         string
	WorkloadName         string
	RuntimeImage         string
	ModelURIHash         string
	CommandHash          string
	ArgsHash             string
	RuntimeArgsHash      string
	RuntimeEnvHash       string
	RuntimeConfigFactors map[string]string
	// Group is the Pod's place in a multi-node group, nil for a Pod that serves its model alone.
	Group *GroupFactors
}

// GroupFactors describe a Pod's place in a group of Pods that serve one model on several nodes.
type GroupFactors struct {
	// Size is the number of Pods of the group, the leader included.
	Size int32
	// WorkerIndex is the Pod's index in the group, 0 for the leader.
	WorkerIndex int32
	// LeaderRuntimeHash is the RuntimeHash of the group's leader.
	LeaderRuntimeHash string
}

type imageReferenceType int

const (
	imageReferenceFloating imageReferenceType = iota
	imageReferenceTag
	imageReferenceDigest
)

func Build(identityFactors KernelCacheIdentityFactors) (v1alpha1.KernelCacheIdentity, error) {
	normalizedFactors, imageType, err := validateAndClassifyIdentityFactors(identityFactors)
	if err != nil {
		return v1alpha1.KernelCacheIdentity{}, err
	}

	identity := v1alpha1.KernelCacheIdentity{
		Factors: buildIdentityFactors(normalizedFactors),
	}
	switch imageType {
	case imageReferenceFloating:
		return identity, nil
	case imageReferenceTag:
		identity.Footprints.CompatibilityFootprint = calculateCompatibilityFootprint(normalizedFactors)
	case imageReferenceDigest:
		identity.Footprints.CompatibilityFootprint = calculateCompatibilityFootprint(normalizedFactors)
		identity.Footprints.WorkloadFootprint = calculateWorkloadFootprint(normalizedFactors)
	}
	return identity, nil
}

func validateAndClassifyIdentityFactors(identityFactors KernelCacheIdentityFactors) (KernelCacheIdentityFactors, imageReferenceType, error) {
	if identityFactors.Namespace == "" || identityFactors.WorkloadKind == "" || identityFactors.WorkloadName == "" {
		return KernelCacheIdentityFactors{}, imageReferenceFloating, errors.New("namespace, workload kind, and workload name are required")
	}
	if !IsSHA256(identityFactors.ModelURIHash) {
		return KernelCacheIdentityFactors{}, imageReferenceFloating, errors.New("model URI hash is required and must be a SHA-256 value")
	}

	for _, hash := range []string{identityFactors.RuntimeArgsHash, identityFactors.RuntimeEnvHash} {
		if hash != "" && !IsSHA256(hash) {
			return KernelCacheIdentityFactors{}, imageReferenceFloating, errors.New("runtime argument and environment hashes must be SHA-256 values")
		}
	}
	if group := identityFactors.Group; group != nil {
		if group.WorkerIndex < 0 || group.WorkerIndex >= group.Size {
			return KernelCacheIdentityFactors{}, imageReferenceFloating, fmt.Errorf("worker %d is not in a group of %d", group.WorkerIndex, group.Size)
		}
		if !IsSHA256(group.LeaderRuntimeHash) {
			return KernelCacheIdentityFactors{}, imageReferenceFloating, errors.New("the runtime hash of the group's leader must be a SHA-256 value")
		}
	}
	identityFactors.RuntimeImage = NormalizeRuntimeImage(identityFactors.RuntimeImage)
	imageType, err := classifyImageReference(identityFactors.RuntimeImage)
	if err != nil {
		return KernelCacheIdentityFactors{}, imageReferenceFloating, err
	}
	return identityFactors, imageType, nil
}

// RuntimeHash identifies a runtime by the factors that select its caches, without the workload
// and the group that it runs in: its image, model, and the arguments, environment and options that
// can change what it compiles. It is empty for an image without a version, which no cache fits.
func RuntimeHash(identityFactors KernelCacheIdentityFactors) (string, error) {
	runtime := KernelCacheIdentityFactors{
		Namespace:            "-",
		WorkloadKind:         "-",
		WorkloadName:         "-",
		RuntimeImage:         identityFactors.RuntimeImage,
		ModelURIHash:         identityFactors.ModelURIHash,
		RuntimeArgsHash:      identityFactors.RuntimeArgsHash,
		RuntimeEnvHash:       identityFactors.RuntimeEnvHash,
		RuntimeConfigFactors: identityFactors.RuntimeConfigFactors,
	}
	normalized, imageType, err := validateAndClassifyIdentityFactors(runtime)
	if err != nil || imageType == imageReferenceFloating {
		return "", err
	}
	return calculateCompatibilityFootprint(normalized), nil
}

// addGroupFactors adds the factors of the Pod's place in its group, when it has one.
func addGroupFactors(factors map[string]string, group *GroupFactors) {
	if group == nil {
		return
	}
	factors[GroupSizeFactor] = strconv.FormatInt(int64(group.Size), 10)
	factors[GroupWorkerIndexFactor] = strconv.FormatInt(int64(group.WorkerIndex), 10)
	factors[GroupLeaderRuntimeHashFactor] = group.LeaderRuntimeHash
}

func buildIdentityFactors(identityFactors KernelCacheIdentityFactors) map[string]string {
	factorValues := map[string]string{
		NamespaceFactor:    identityFactors.Namespace,
		WorkloadKindFactor: identityFactors.WorkloadKind,
		WorkloadNameFactor: identityFactors.WorkloadName,
		RuntimeImageFactor: identityFactors.RuntimeImage,
		ModelURIHashFactor: identityFactors.ModelURIHash,
	}
	addOptionalFactor(factorValues, CommandHashFactor, identityFactors.CommandHash)
	addOptionalFactor(factorValues, ArgsHashFactor, identityFactors.ArgsHash)
	addOptionalFactor(factorValues, RuntimeArgsHashFactor, identityFactors.RuntimeArgsHash)
	addOptionalFactor(factorValues, RuntimeEnvHashFactor, identityFactors.RuntimeEnvHash)
	addRuntimeConfigFactors(factorValues, identityFactors.RuntimeConfigFactors)
	addGroupFactors(factorValues, identityFactors.Group)
	return factorValues
}

func calculateCompatibilityFootprint(identityFactors KernelCacheIdentityFactors) string {
	compatibility := map[string]string{
		RuntimeImageFactor: identityFactors.RuntimeImage,
		ModelURIHashFactor: identityFactors.ModelURIHash,
	}
	addOptionalFactor(compatibility, RuntimeArgsHashFactor, identityFactors.RuntimeArgsHash)
	addOptionalFactor(compatibility, RuntimeEnvHashFactor, identityFactors.RuntimeEnvHash)
	addRuntimeConfigFactors(compatibility, identityFactors.RuntimeConfigFactors)
	addGroupFactors(compatibility, identityFactors.Group)
	return Calculate(compatibility)
}

func calculateWorkloadFootprint(identityFactors KernelCacheIdentityFactors) string {
	workload := map[string]string{
		NamespaceFactor:    identityFactors.Namespace,
		WorkloadKindFactor: identityFactors.WorkloadKind,
		WorkloadNameFactor: identityFactors.WorkloadName,
		RuntimeImageFactor: identityFactors.RuntimeImage,
		ModelURIHashFactor: identityFactors.ModelURIHash,
	}
	addOptionalFactor(workload, CommandHashFactor, identityFactors.CommandHash)
	addOptionalFactor(workload, ArgsHashFactor, identityFactors.ArgsHash)
	addGroupFactors(workload, identityFactors.Group)
	return Calculate(workload)
}

func ModelURIHash(raw string) string {
	if raw == "" {
		return ""
	}
	uri, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	uri.User = nil
	uri.RawQuery = ""
	uri.ForceQuery = false
	uri.Fragment = ""
	// One model, however it is spelled: scheme and host are case-insensitive, and a trailing
	// slash names the same folder.
	uri.Scheme = strings.ToLower(uri.Scheme)
	uri.Host = strings.ToLower(uri.Host)
	if trimmed := strings.TrimRight(uri.Path, "/"); trimmed != "" {
		uri.Path = trimmed
	}
	uri.RawPath = ""
	return HashStrings([]string{uri.String()})
}

func HashStrings(values []string) string {
	encoded, _ := json.Marshal(values)
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("sha256:%x", sum)
}

func Calculate(factors map[string]string) string {
	encoded, _ := json.Marshal(factors)
	sum := sha256.Sum256(encoded)
	return fmt.Sprintf("sha256:%x", sum)
}

func IsSHA256(value string) bool {
	if !strings.HasPrefix(value, "sha256:") || len(value) != len("sha256:")+64 {
		return false
	}
	for _, character := range strings.TrimPrefix(value, "sha256:") {
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

func addOptionalFactor(factors map[string]string, key, value string) {
	if value != "" {
		factors[key] = value
	}
}

func addRuntimeConfigFactors(factors, runtimeConfigFactors map[string]string) {
	for key, value := range runtimeConfigFactors {
		if !isDefinedRuntimeConfigFactor(key) || value == "" {
			continue
		}
		factors[key] = value
	}
}

func classifyImageReference(image string) (imageReferenceType, error) {
	image = strings.TrimSpace(image)
	if image == "" || strings.ContainsAny(image, " \t\n") {
		return imageReferenceFloating, errors.New("runtime image is required")
	}
	if at := strings.LastIndex(image, "@sha256:"); at >= 0 {
		if at == 0 || !IsSHA256(image[at+1:]) {
			return imageReferenceFloating, errors.New("runtime image digest is invalid")
		}
		return imageReferenceDigest, nil
	}
	if strings.Contains(image, "@") {
		return imageReferenceFloating, errors.New("runtime image digest is unsupported")
	}

	lastSlash := strings.LastIndex(image, "/")
	lastColon := strings.LastIndex(image, ":")
	if lastColon <= lastSlash {
		return imageReferenceFloating, nil
	}
	tag := image[lastColon+1:]
	if tag == "" {
		return imageReferenceFloating, errors.New("runtime image tag is empty")
	}
	if tag == "latest" {
		return imageReferenceFloating, nil
	}
	return imageReferenceTag, nil
}
