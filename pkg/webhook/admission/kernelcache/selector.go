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

package kernelcache

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/blocked"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

type kernelCacheMatch string

const (
	kernelCacheMatchWorkload      kernelCacheMatch = "Workload"
	kernelCacheMatchCompatibility kernelCacheMatch = "Compatibility"
)

// kernelCacheCandidate is a KernelCache that fits a Pod.
type kernelCacheCandidate struct {
	cache     *v1alpha1.KernelCache
	matchType kernelCacheMatch
	// problem is why the Pod goes without the cache, nil when it can have it.
	problem error
	// captureAgain is set for a cache that will never be usable: a Pod may capture another one.
	captureAgain bool
	// lostImage is set for a cache whose image is gone from the registry.
	lostImage bool
}

// fittingKernelCaches returns the caches that fit the identity of a Pod and a GPU or CPU model that
// it can land on: first those of its workload, then those of others, each in the order of their names.
func fittingKernelCaches(kernelCaches []v1alpha1.KernelCache, requested v1alpha1.KernelCacheIdentity, gpus podGPUs) []*kernelCacheCandidate {
	var fitting []*kernelCacheCandidate
	for index := range kernelCaches {
		cache := &kernelCaches[index]
		// A KernelCache that is being deleted may lose its image from the registry at any moment.
		if !cache.DeletionTimestamp.IsZero() || !gpus.canGet(targetOf(cache)) {
			continue
		}
		if match := matchFootprints(requested.Footprints, cache.Spec.Artifact.Identity.Footprints); match != "" {
			fitting = append(fitting, &kernelCacheCandidate{cache: cache, matchType: match})
		}
	}
	slices.SortStableFunc(fitting, func(a, b *kernelCacheCandidate) int {
		if a.matchType != b.matchType {
			if a.matchType == kernelCacheMatchWorkload {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.cache.Name, b.cache.Name)
	})
	return fitting
}

// matchFootprints returns how a cache fits, or nothing when it does not. A cache of the same workload
// must be compatible as well: its settings may have changed since.
func matchFootprints(requested, cached v1alpha1.KernelCacheFootprints) kernelCacheMatch {
	switch {
	case requested.CompatibilityFootprint == "" || requested.CompatibilityFootprint != cached.CompatibilityFootprint:
		return ""
	case requested.WorkloadFootprint != "" && requested.WorkloadFootprint == cached.WorkloadFootprint:
		return kernelCacheMatchWorkload
	default:
		return kernelCacheMatchCompatibility
	}
}

// verificationProblem returns why the signature of a cache does not allow its use, or nil.
func verificationProblem(cache *v1alpha1.KernelCache, cfg *kernelcacheconfig.KernelCacheConfig) error {
	if cfg.ArtifactSecurity.Mode == "" || cfg.ArtifactSecurity.Mode == "none" {
		return nil
	}
	verification := cache.Status.Verification
	switch {
	case verification == nil || verification.Mode != cfg.ArtifactSecurity.Mode:
		return errors.New("its signature is not checked yet")
	case imageLost(cache):
		return errors.New(verification.Message)
	case verification.State != v1alpha1.KernelCacheArtifactSecurityStateSucceeded || !verification.Verified:
		return fmt.Errorf("the check of its signature failed: %s: %s", verification.Reason, verification.Message)
	default:
		return nil
	}
}

// verificationFailed reports whether the signature of a cache was checked and is not good.
func verificationFailed(cache *v1alpha1.KernelCache) bool {
	verification := cache.Status.Verification
	return verification != nil && verification.State == v1alpha1.KernelCacheArtifactSecurityStateFailed
}

// imageLost reports whether the signature of a cache could not be checked because the registry no longer
// has the image.
func imageLost(cache *v1alpha1.KernelCache) bool {
	return verificationFailed(cache) && cache.Status.Verification.Reason == kernelcacheutil.KernelCacheReasonImageNotFound
}

// nodeProblem returns why a cache would keep a Pod from starting on a node that it can land on, or
// that no node has the cache ready, or nil. landing are the names of the nodes that take the Pod now.
// The Pod loses the cache for all of them, since nothing but the scheduler decides between them.
func nodeProblem(cache *v1alpha1.KernelCache, nodes []v1alpha1.KernelCacheNode, landing map[string]bool, now time.Time) error {
	ready := false
	for index := range nodes {
		node := &nodes[index]
		info, found := node.Status.CacheStatus[kernelCacheUsageRef(cache)]
		if !found || info.ImageReference != cache.Spec.Artifact.ImageReference || info.Footprints != cache.Spec.Artifact.Identity.Footprints {
			continue
		}
		ready = ready || info.State == v1alpha1.KernelCacheNodePreparationStateReady
		if !landing[node.Name] {
			continue
		}
		if problem := blocked.NodeProblem(info, now); problem != "" {
			return fmt.Errorf("the node %s, which the Pod can land on, cannot get it: %s", node.Name, problem)
		}
	}
	if !ready {
		return errors.New("no node has it ready yet")
	}
	return nil
}
