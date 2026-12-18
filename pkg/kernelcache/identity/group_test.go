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

package identity

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func deploymentFactors(image string) KernelCacheIdentityFactors {
	return KernelCacheIdentityFactors{
		Namespace:            "inference",
		WorkloadKind:         "Deployment",
		WorkloadName:         "qwen",
		RuntimeImage:         image,
		ModelURIHash:         ModelURIHash("hf://Qwen/Qwen3-4B"),
		CommandHash:          HashStrings([]string{"vllm", "serve"}),
		ArgsHash:             HashStrings([]string{"Qwen/Qwen3-4B", "--tensor-parallel-size", "2"}),
		RuntimeArgsHash:      HashStrings([]string{"Qwen/Qwen3-4B", "\x00options"}),
		RuntimeEnvHash:       HashStrings([]string{"VLLM_USE_AOT_COMPILE=1"}),
		RuntimeConfigFactors: map[string]string{TensorParallelSizeFactor: "2"},
	}
}

const digestImage = "vllm/vllm-openai@sha256:1111111111111111111111111111111111111111111111111111111111111111"

// The footprints of a Deployment are what select the caches that exist: the values are those of
// the release before groups, so that an upgrade keeps every cache.
func TestDeploymentFootprintsAreUnchanged(t *testing.T) {
	identity, err := Build(deploymentFactors("vllm/vllm-openai:v0.35.0"))
	require.NoError(t, err)
	require.Equal(t, "sha256:b908f5f15b5fd8afb2449ec1c67f1ade8408b794f4e15c11f9eea4e13094e4a8", identity.Footprints.CompatibilityFootprint)
	require.Empty(t, identity.Footprints.WorkloadFootprint)
	require.NotContains(t, identity.Factors, GroupSizeFactor)

	identity, err = Build(deploymentFactors(digestImage))
	require.NoError(t, err)
	require.Equal(t, "sha256:f1e5af1086ce131b567e2911812539227a563eef6590abc26c0b292305b7baf5", identity.Footprints.CompatibilityFootprint)
	require.Equal(t, "sha256:3419dd45c0e5ebc12d8cc62f942855d1cf8d04e8fb0e2e421abacd4a7bd70b1e", identity.Footprints.WorkloadFootprint)
}

func groupFactors(size, index int32, leaderRuntimeHash string) KernelCacheIdentityFactors {
	factors := deploymentFactors(digestImage)
	factors.WorkloadKind = "LeaderWorkerSet"
	factors.Group = &GroupFactors{Size: size, WorkerIndex: index, LeaderRuntimeHash: leaderRuntimeHash}
	return factors
}

// Each node of a group compiles its own ranks, so each place in the group has caches of its own.
func TestGroupFactorsSelectTheCachesOfOnePlace(t *testing.T) {
	leader := HashStrings([]string{"leader"})
	identity, err := Build(groupFactors(2, 1, leader))
	require.NoError(t, err)
	require.Equal(t, "2", identity.Factors[GroupSizeFactor])
	require.Equal(t, "1", identity.Factors[GroupWorkerIndexFactor])
	require.Equal(t, leader, identity.Factors[GroupLeaderRuntimeHashFactor])

	footprints := map[string]string{}
	for name, factors := range map[string]KernelCacheIdentityFactors{
		"worker 1 of 2":        groupFactors(2, 1, leader),
		"leader of 2":          groupFactors(2, 0, leader),
		"worker 1 of 3":        groupFactors(3, 1, leader),
		"another leader":       groupFactors(2, 1, HashStrings([]string{"other leader"})),
		"a Pod without groups": deploymentFactors(digestImage),
	} {
		identity, err := Build(factors)
		require.NoError(t, err, name)
		for other, footprint := range footprints {
			require.NotEqual(t, footprint, identity.Footprints.CompatibilityFootprint, "%s and %s", name, other)
		}
		footprints[name] = identity.Footprints.CompatibilityFootprint
	}

	worker, err := Build(groupFactors(2, 1, leader))
	require.NoError(t, err)
	otherWorker, err := Build(groupFactors(3, 2, leader))
	require.NoError(t, err)
	require.NotEqual(t, worker.Footprints.WorkloadFootprint, otherWorker.Footprints.WorkloadFootprint)
}

func TestGroupFactorsMustDescribeAPlace(t *testing.T) {
	leader := HashStrings([]string{"leader"})
	for name, group := range map[string]*GroupFactors{
		"no Pods":                {Size: 0, WorkerIndex: 0, LeaderRuntimeHash: leader},
		"worker past the group":  {Size: 2, WorkerIndex: 2, LeaderRuntimeHash: leader},
		"negative worker":        {Size: 2, WorkerIndex: -1, LeaderRuntimeHash: leader},
		"no leader runtime":      {Size: 2, WorkerIndex: 1},
		"leader runtime no hash": {Size: 2, WorkerIndex: 1, LeaderRuntimeHash: "abc"},
	} {
		t.Run(name, func(t *testing.T) {
			factors := deploymentFactors(digestImage)
			factors.Group = group
			_, err := Build(factors)
			require.Error(t, err)
		})
	}
}

// A Ray worker compiles what its leader's runtime tells it, so the leader's runtime is a factor of
// the worker. It is the runtime alone: the leader's place and workload do not count.
func TestRuntimeHash(t *testing.T) {
	base := deploymentFactors(digestImage)
	hash, err := RuntimeHash(base)
	require.NoError(t, err)
	require.True(t, IsSHA256(hash))

	same := base
	same.Namespace, same.WorkloadKind, same.WorkloadName = "other", "LeaderWorkerSet", "other"
	same.CommandHash, same.ArgsHash = HashStrings([]string{"sh"}), HashStrings([]string{"-c"})
	same.Group = &GroupFactors{Size: 2, WorkerIndex: 0, LeaderRuntimeHash: hash}
	sameHash, err := RuntimeHash(same)
	require.NoError(t, err)
	require.Equal(t, hash, sameHash)

	for name, change := range map[string]func(*KernelCacheIdentityFactors){
		"image":     func(f *KernelCacheIdentityFactors) { f.RuntimeImage = "vllm/vllm-openai:v0.36.0" },
		"model":     func(f *KernelCacheIdentityFactors) { f.ModelURIHash = ModelURIHash("hf://Qwen/Qwen3-8B") },
		"arguments": func(f *KernelCacheIdentityFactors) { f.RuntimeArgsHash = HashStrings([]string{"--max-model-len"}) },
		"env":       func(f *KernelCacheIdentityFactors) { f.RuntimeEnvHash = HashStrings([]string{"VLLM_X=1"}) },
		"options": func(f *KernelCacheIdentityFactors) {
			f.RuntimeConfigFactors = map[string]string{TensorParallelSizeFactor: "4"}
		},
	} {
		changed := deploymentFactors(digestImage)
		change(&changed)
		changedHash, err := RuntimeHash(changed)
		require.NoError(t, err, name)
		require.NotEqual(t, hash, changedHash, name)
	}

	floating := deploymentFactors("vllm/vllm-openai")
	floatingHash, err := RuntimeHash(floating)
	require.NoError(t, err)
	require.Empty(t, floatingHash, "an image without a version names no runtime")
}
