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

package reconcilers

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	kernelcachesecurity "github.com/talt5/localmodelcache/pkg/kernelcache/security"
	kernelcachetypes "github.com/talt5/localmodelcache/pkg/kernelcache/types"
)

// reconcileArtifactVerification checks the signature of the cache image and records the result. A
// cache that passed stays verified: its image is named by digest and cannot change, so a later
// check could only fail for a reason that says nothing about it, such as a signing certificate
// that expired since, a renewed CA or a registry that is down.
func (r *KernelCacheReconciler) reconcileArtifactVerification(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	config *kernelcacheconfig.KernelCacheConfig,
) (v1alpha1.KernelCacheVerificationStatus, error) {
	if previous := kernelCache.Status.Verification; previous != nil && previous.Mode == artifactSecurityMode(config) && verificationPassed(*previous) {
		return *previous, nil
	}
	verification := r.verifyArtifact(ctx, kernelCache, config)
	return verification, r.updateVerificationStatus(ctx, kernelCache, verification)
}

func verificationPassed(verification v1alpha1.KernelCacheVerificationStatus) bool {
	return verification.Verified || verification.State == v1alpha1.KernelCacheArtifactSecurityStateSkipped
}

// verificationRetryAfter is when to check a cache again that did not pass.
func verificationRetryAfter(verification v1alpha1.KernelCacheVerificationStatus) time.Duration {
	switch verification.Reason {
	case reasonVerifierUnavailable, reasonRegistryUnavailable, reasonImageNotFound:
		return verificationRetryDelay
	default:
		return failedVerificationRetryDelay
	}
}

// verifyArtifact checks the signature of the cache image with the configured CA and identity.
func (r *KernelCacheReconciler) verifyArtifact(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	config *kernelcacheconfig.KernelCacheConfig,
) v1alpha1.KernelCacheVerificationStatus {
	mode := artifactSecurityMode(config)
	if mode == artifactSecurityModeNone {
		return v1alpha1.KernelCacheVerificationStatus{
			Mode:    mode,
			State:   v1alpha1.KernelCacheArtifactSecurityStateSkipped,
			Reason:  "VerificationNotConfigured",
			Message: "artifact verification is not configured",
		}
	}
	failed := func(reason, message string) v1alpha1.KernelCacheVerificationStatus {
		return v1alpha1.KernelCacheVerificationStatus{
			Mode: mode, State: v1alpha1.KernelCacheArtifactSecurityStateFailed, Reason: reason, Message: message,
		}
	}

	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	verifier, err := kernelcachesecurity.NewVerifier(ctx, artifactSecurityConfig(config), kernelcachesecurity.NewKubernetesSecretSource(reader))
	if err != nil {
		return failed(reasonVerifierUnavailable, err.Error())
	}
	image := kernelCache.Spec.Artifact.ImageReference
	registryAccess, err := registry.NewControllerRegistryAccess(ctx, reader, kernelCache.Namespace, config.Registry, image)
	if err != nil {
		return failed(reasonRegistryUnavailable, err.Error())
	}
	if r.ImageProbe != nil {
		// A cache that a backup or GitOps brings back was never checked. Its image went with the cache
		// that was deleted, and can come back as well. So the registry is asked now, and checkImage goes
		// by this answer, not by one from before.
		lost := r.ImageProbe.Check(ctx, 0, reader, kernelCache.Namespace, config.Registry, image)
		if errors.Is(lost, registry.ErrImageNotFound) {
			return failed(reasonImageNotFound, lost.Error())
		}
	}
	claims := artifactClaims(kernelCache.Spec.Artifact)
	result, err := verifier.Verify(ctx, kernelcachetypes.VerifyRequest{
		ImageRef: image,
		Claims:   claims,
		RegistrySettings: kernelcachetypes.RegistrySettings{
			RegistryTransport:     registryAccess.Transport,
			RegistryAuthenticator: registryAccess.Authenticator,
			RegistryInsecure:      registryAccess.Insecure,
		},
	})
	if err != nil {
		return failed(reasonRegistryUnavailable, err.Error())
	}
	if _, digest, _ := strings.Cut(image, "@"); result.Digest != digest {
		return failed("VerifiedDigestMismatch", fmt.Sprintf("verifier returned digest %q for artifact %q", result.Digest, image))
	}
	if result.ClaimsMismatch {
		return failed(reasonTargetMismatch, targetMismatchMessage(result.SignedClaims, claims))
	}
	if !result.Verified {
		return failed(reasonVerificationFailed, result.Reason)
	}
	now := metav1.Now()
	return v1alpha1.KernelCacheVerificationStatus{
		Mode:       mode,
		State:      v1alpha1.KernelCacheArtifactSecurityStateSucceeded,
		Verified:   true,
		Reason:     "VerificationSucceeded",
		Message:    "artifact verification completed",
		VerifiedAt: &now,
	}
}

// artifactClaims are what the signature of a captured image says that it was captured for. The
// controller signs them with the image, and a KernelCache that names the image passes its check only
// when its artifact says the same: no cache can name an image for another GPU, CPU or configuration.
func artifactClaims(artifact v1alpha1.KernelCacheArtifact) map[string]string {
	return map[string]string{
		constants.KernelCacheGPUModelClaim:               artifact.GPUModel,
		constants.KernelCacheCPUModelClaim:               artifact.CPUModel,
		constants.KernelCacheCompatibilityFootprintClaim: artifact.Identity.Footprints.CompatibilityFootprint,
	}
}

// artifactClaimNames name the claims in messages.
var artifactClaimNames = []struct{ key, name string }{
	{constants.KernelCacheGPUModelClaim, "GPU model"},
	{constants.KernelCacheCPUModelClaim, "CPU model"},
	{constants.KernelCacheCompatibilityFootprintClaim, "configuration"},
}

// targetMismatchMessage says what the image of a cache was captured for, where the cache says
// otherwise.
func targetMismatchMessage(signed, claims map[string]string) string {
	var differences []string
	for _, claim := range artifactClaimNames {
		if made, said := signed[claim.key], claims[claim.key]; made != said {
			differences = append(differences, fmt.Sprintf("%s %s, not %s", claim.name, claimValue(made), claimValue(said)))
		}
	}
	if len(differences) == 0 {
		return "the signature of the image does not say what the image was captured for, since it is older than that " +
			"check. Delete this KernelCache and its KernelCacheCapture, and the next Pod captures again"
	}
	return "the image was captured for " + strings.Join(differences, "; ")
}

func claimValue(value string) string {
	if value == "" {
		return "none"
	}
	return strconv.Quote(value)
}

func (r *KernelCacheReconciler) updateVerificationStatus(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	verification v1alpha1.KernelCacheVerificationStatus,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCache{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(kernelCache), current); err != nil {
			return err
		}
		if reflect.DeepEqual(current.Status.Verification, &verification) {
			return nil
		}
		current.Status.Verification = &verification
		return r.Status().Update(ctx, current)
	})
}

func (r *KernelCacheReconciler) updateStatus(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	state v1alpha1.KernelCacheState,
	nodeCount int,
	reason string,
	message string,
	mountType v1alpha1.KernelCacheMountType,
) error {
	return r.updateStatusWithCounts(ctx, kernelCache, state, nodeCount, 0, 0, 0, reason, message, mountType)
}

func (r *KernelCacheReconciler) updateStatusWithCounts(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	state v1alpha1.KernelCacheState,
	nodeCount int,
	nodesReady int,
	nodesPreparing int,
	nodesError int,
	reason string,
	message string,
	mountType v1alpha1.KernelCacheMountType,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.KernelCache{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(kernelCache), current); err != nil {
			return err
		}

		desiredStatus := current.Status.DeepCopy()
		if desiredStatus == nil {
			desiredStatus = &v1alpha1.KernelCacheStatus{}
		}
		desiredStatus.State = state
		desiredStatus.MountType = mountType
		desiredStatus.Counts = &v1alpha1.KernelCacheCounts{
			NodeCount:      nodeCount,
			NodesReady:     nodesReady,
			NodesPreparing: nodesPreparing,
			NodesError:     nodesError,
		}
		meta.SetStatusCondition(&desiredStatus.Conditions, metav1.Condition{
			Type:               kernelCacheReadyConditionType,
			Status:             conditionStatusForKernelCacheState(state),
			ObservedGeneration: current.Generation,
			Reason:             reason,
			Message:            message,
		})

		if reflect.DeepEqual(current.Status, *desiredStatus) {
			return nil
		}
		current.Status = *desiredStatus
		return r.Status().Update(ctx, current)
	})
}

type kernelCacheAggregate struct {
	State          v1alpha1.KernelCacheState
	NodeCount      int
	NodesReady     int
	NodesPreparing int
	NodesError     int
	Reason         string
	Message        string
}

func (r *KernelCacheReconciler) aggregateKernelCacheStatus(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	readyNodes *corev1.NodeList,
) (kernelCacheAggregate, error) {
	kernelCacheNodes := &v1alpha1.KernelCacheNodeList{}
	if err := r.List(ctx, kernelCacheNodes); err != nil {
		return kernelCacheAggregate{}, err
	}
	target := gpumodel.TargetOf(kernelCache.Spec.Artifact.GPUModel, kernelCache.Spec.Artifact.CPUModel)
	reports := make(map[string]*v1alpha1.KernelCacheNodeStatus, len(kernelCacheNodes.Items))
	for i := range kernelCacheNodes.Items {
		reports[kernelCacheNodes.Items[i].Name] = &kernelCacheNodes.Items[i].Status
	}
	expectedNodes := make([]string, 0, len(readyNodes.Items))
	for i := range readyNodes.Items {
		name := readyNodes.Items[i].Name
		// A node whose agent has not reported yet counts as preparing.
		if report, reported := reports[name]; !reported || target.FitsNode(report.GPUModels, report.CPUModels) {
			expectedNodes = append(expectedNodes, name)
		}
	}
	if len(expectedNodes) == 0 {
		reason, message := noNodeForTarget(target, capturedKernelCache(kernelCache))
		return kernelCacheAggregate{
			State:   v1alpha1.KernelCacheStatePending,
			Reason:  reason,
			Message: message,
		}, nil
	}
	return aggregateKernelCacheNodeStatuses(kernelCache, expectedNodes, kernelCacheNodes), nil
}

// noNodeForTarget says why no ready node of the group loads a cache made for the target. A
// cache that names no model was captured before 0.7, or made by hand.
func noNodeForTarget(target gpumodel.Target, captured bool) (reason, message string) {
	const unnamed = "the cache names neither the GPU model nor the CPU model that it was made on, so no node loads it; "
	switch {
	case target.GPUModel != "":
		return reasonNoNodeWithGPUModel, "no ready node of the node group has only GPUs of the model " + target.GPUModel
	case target.CPUModel != "":
		return reasonNoNodeWithCPUModel, "no ready node of the node group without an NVIDIA GPU has only CPUs of the model " + target.CPUModel
	case captured:
		return reasonNoNodeWithCPUModel, unnamed + "the next Pod of its Deployment captures a new one, and this one can be deleted"
	default:
		return reasonNoNodeWithCPUModel, unnamed + "create it again with spec.artifact.gpuModel or spec.artifact.cpuModel"
	}
}

func aggregateKernelCacheNodeStatuses(
	kernelCache *v1alpha1.KernelCache,
	expectedNodes []string,
	kernelCacheNodes *v1alpha1.KernelCacheNodeList,
) kernelCacheAggregate {
	cacheKey := kernelCache.Namespace + "/" + kernelCache.Name
	nodeStatuses := make(map[string]v1alpha1.KernelCacheNodeCacheInfo, len(kernelCacheNodes.Items))
	for i := range kernelCacheNodes.Items {
		if cacheInfo, ok := kernelCacheNodes.Items[i].Status.CacheStatus[cacheKey]; ok {
			nodeStatuses[kernelCacheNodes.Items[i].Name] = cacheInfo
		}
	}

	aggregate := kernelCacheAggregate{
		State:     v1alpha1.KernelCacheStatePending,
		NodeCount: len(expectedNodes),
		Reason:    reasonWaitingForPreparation,
		Message:   "waiting for node cache preparation status",
	}
	failed, problem := []string{}, ""
	// The message must not change with the order in which the cache lists the nodes.
	for _, nodeName := range slices.Sorted(slices.Values(expectedNodes)) {
		cacheInfo, exists := nodeStatuses[nodeName]
		if !exists {
			aggregate.NodesPreparing++
			continue
		}
		switch cacheInfo.State {
		case v1alpha1.KernelCacheNodePreparationStateReady:
			aggregate.NodesReady++
		case v1alpha1.KernelCacheNodePreparationStateError:
			aggregate.NodesError++
			failed = append(failed, nodeName)
			if problem == "" && cacheInfo.Message != "" {
				problem = " On " + nodeName + ": " + cacheInfo.Message
			}
		default:
			aggregate.NodesPreparing++
		}
	}

	switch {
	case aggregate.NodesError > 0:
		aggregate.State = v1alpha1.KernelCacheStateError
		aggregate.Reason = reasonPreparationFailed
		aggregate.Message = fmt.Sprintf("%d of %d nodes cannot get the cache: %s.", aggregate.NodesError, aggregate.NodeCount, listNodes(failed))
		if aggregate.NodesReady > 0 {
			aggregate.State = v1alpha1.KernelCacheStateDegraded
			// The webhook leaves the cache out of a Pod that can land on a node that cannot get it.
			aggregate.Message += " Pods that can land on none of them still load it."
		}
		aggregate.Message += problem
	case aggregate.NodeCount > 0 && aggregate.NodesReady == aggregate.NodeCount:
		aggregate.State = v1alpha1.KernelCacheStateReady
		aggregate.Reason = reasonCacheReady
		aggregate.Message = "cache is ready on all selected nodes"
	case aggregate.NodesPreparing > 0:
		aggregate.State = v1alpha1.KernelCacheStatePreparing
		aggregate.Reason = reasonPreparing
		aggregate.Message = "cache preparation is in progress"
	}
	return aggregate
}

// listNodes names the first nodes, since a group can have hundreds of them.
func listNodes(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

func conditionStatusForKernelCacheState(state v1alpha1.KernelCacheState) metav1.ConditionStatus {
	if state == v1alpha1.KernelCacheStateReady {
		return metav1.ConditionTrue
	}
	return metav1.ConditionFalse
}
