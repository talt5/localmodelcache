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
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/nodegroup"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
	"github.com/talt5/localmodelcache/pkg/utils"
)

// KernelCacheReconciler prepares KernelCache artifacts on the selected nodes
// and reconciles the shared prefetch authorization used by those artifacts.
type KernelCacheReconciler struct {
	client.Client
	Reader                     client.Reader
	Log                        logr.Logger
	Recorder                   events.EventRecorder
	prefetchAuthorizationMutex sync.Mutex
	// ImageProbe, when set, finds caches whose image is gone from the registry. It reuses its
	// answers between the many times that a KernelCache is reconciled.
	ImageProbe *registry.Probe
	// LostImages, when set, brings the caches whose image the webhook did not find in the registry.
	LostImages <-chan event.GenericEvent
}

const (
	kernelCacheReadyConditionType = "Ready"
	reasonNodeGroupNotFound       = "NodeGroupNotFound"
	reasonNoMatchingNodes         = "NoMatchingNodes"
	reasonNoNodeWithGPUModel      = "NoNodeWithGPUModel"
	reasonNoNodeWithCPUModel      = "NoNodeWithCPUModel"
	reasonNoReadyNodes            = "NoReadyNodes"
	reasonConfigError             = "ConfigError"
	reasonFeatureDisabled         = "FeatureDisabled"
	reasonVerificationFailed      = "VerificationFailed"
	reasonTargetMismatch          = "TargetMismatch"
	reasonVerifierUnavailable     = "VerifierUnavailable"
	reasonRegistryUnavailable     = "RegistryUnavailable"
	reasonStorageError            = "StorageError"
	reasonWaitingForPreparation   = "WaitingForPreparation"
	reasonPreparing               = "Preparing"
	reasonCacheReady              = "CacheReady"
	reasonPreparationFailed       = "PreparationFailed"
	reasonImageNotFound           = kernelcacheutil.KernelCacheReasonImageNotFound
	// verificationRetryDelay is how soon a cache is checked again when the check could not be made,
	// usually because the registry is down or does not have the image yet. The rate limiter would back
	// off to about 16 minutes, and the cache would stay unusable that long after the image is there.
	verificationRetryDelay = time.Minute
	// failedVerificationRetryDelay is how soon a cache is checked again whose signature is missing
	// or not trusted: somebody may have signed it since, or changed the trust bundle.
	failedVerificationRetryDelay = 10 * time.Minute
	// imageCheckInterval is how often the registry is asked whether it still has the image of a
	// cache. The webhook tells the controller sooner when a Pod could have had the cache.
	imageCheckInterval = time.Hour
	// imageAnswerMaxAge is how long the answer is reused, and how often the registry is asked for a
	// missing image.
	imageAnswerMaxAge = 10 * time.Minute
	// lostImageAdvice ends the message of a cache whose image is gone from the registry.
	lostImageAdvice = "; Pods start without this cache. Delete the KernelCache, and the next Pod captures again"
)

// storageErrorRetry brings back a KernelCache with the reason StorageError. Most of its causes are
// outside of what the controller watches: a job namespace that is missing, a quota or a policy that
// refuses its Jobs, or an API server that did not answer.
var storageErrorRetry = ctrl.Result{RequeueAfter: time.Minute}

func (r *KernelCacheReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	kernelCache := &v1alpha1.KernelCache{}
	if err := r.Get(ctx, req.NamespacedName, kernelCache); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.reconcileCaptureKernelCache(ctx, req); err != nil {
				return ctrl.Result{}, err
			}
			config, configErr := kernelcacheconfig.Load(ctx, r.Client)
			if configErr != nil {
				return ctrl.Result{}, configErr
			}
			cleanupReady, cleanupErr := r.cleanupPrefetchRoleBindingAfterKernelCacheDeletion(ctx, req.Namespace, config)
			if cleanupErr != nil {
				return ctrl.Result{}, cleanupErr
			}
			if !cleanupReady {
				return ctrl.Result{RequeueAfter: time.Minute}, nil
			}
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !kernelCache.DeletionTimestamp.IsZero() {
		return r.finalizeKernelCache(ctx, kernelCache)
	}

	config, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, reasonConfigError, err.Error(), kernelCache.Spec.MountType)
	}
	if err := r.reconcileImageFinalizer(ctx, kernelCache, config); err != nil {
		return ctrl.Result{}, err
	}
	mountType := kernelCache.Spec.MountType
	if mountType == "" {
		mountType = v1alpha1.KernelCacheMountType(config.DefaultMountType)
	}
	if mountType != v1alpha1.KernelCacheMountTypeOCI {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, reasonConfigError, fmt.Sprintf("unsupported KernelCache mount type %q", mountType), mountType)
	}
	if !config.Enabled {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStatePending, 0, reasonFeatureDisabled, "kernel cache is disabled in "+constants.LocalModelConfigMapName, mountType)
	}
	if err := r.reconcileCaptureKernelCacheRef(ctx, kernelCache); err != nil {
		return ctrl.Result{}, err
	}
	verification, err := r.reconcileArtifactVerification(ctx, kernelCache, config)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !verificationPassed(verification) {
		r.Log.Info("The KernelCache artifact is not verified", "kernelCache", client.ObjectKeyFromObject(kernelCache), "reason", verification.Reason, "message", verification.Message)
		message := verification.Message
		if verification.Reason == reasonImageNotFound {
			message += lostImageAdvice
		}
		if err := r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, verification.Reason, message, mountType); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: verificationRetryAfter(verification)}, nil
	}

	if err := r.reconcileKernelCacheUsage(ctx, kernelCache); err != nil {
		return ctrl.Result{}, err
	}

	nodeGroupName := kernelCacheNodeGroupName(kernelCache, config.DefaultNodeGroup)
	if nodeGroupName == "" {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, reasonNodeGroupNotFound, "nodeGroupRef.name is required and default node group is not specified", mountType)
	}
	nodeGroup := &v1alpha1.KernelCacheNodeGroup{}
	if err := r.Get(ctx, client.ObjectKey{Name: nodeGroupName}, nodeGroup); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, reasonNodeGroupNotFound, "referenced KernelCacheNodeGroup was not found", mountType)
		}
		return ctrl.Result{}, err
	}

	readyNodes, notReadyNodes, err := nodegroup.GetNodes(ctx, nodeGroup, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	matchingNodeCount := len(readyNodes.Items) + len(notReadyNodes.Items)
	if matchingNodeCount == 0 {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStatePending, 0, reasonNoMatchingNodes, "no nodes match the referenced KernelCacheNodeGroup", mountType)
	}
	if len(readyNodes.Items) == 0 {
		return ctrl.Result{}, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStatePending, 0, reasonNoReadyNodes, "matching nodes are not ready", mountType)
	}

	if err := r.checkNamespace(ctx, config.JobNamespace); err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	r.prefetchAuthorizationMutex.Lock()
	prefetchAccessReady, err := r.reconcilePrefetchServiceAccountAccess(ctx, kernelCache, config)
	r.prefetchAuthorizationMutex.Unlock()
	if err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	if !prefetchAccessReady {
		return ctrl.Result{RequeueAfter: time.Minute}, nil
	}
	artifactNeedsRequeue, err := r.ensureKernelCacheArtifactPrefetchJobs(ctx, kernelCache, nodeGroup, readyNodes, config)
	if err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	runtimeNeedsRequeue, runtimeErr := r.ensureRuntimeImagePrefetchJobs(ctx, kernelCache, nodeGroup, readyNodes, config)
	if runtimeErr != nil {
		r.Log.Error(runtimeErr, "Unable to prefetch runtime image", "kernelCache", client.ObjectKeyFromObject(kernelCache))
		if r.Recorder != nil {
			note := utils.EventNote(runtimeErr.Error())
			r.Recorder.Eventf(kernelCache, nil, corev1.EventTypeWarning, "RuntimeImagePrefetchFailed", utils.EventAction("PrefetchRuntimeImage", note), "%s", note)
		}
	}

	aggregate, err := r.aggregateKernelCacheStatus(ctx, kernelCache, readyNodes)
	if err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	checkImageAfter := r.checkImage(ctx, kernelCache, config, &aggregate)
	if err := r.updateStatusWithCounts(ctx, kernelCache, aggregate.State, aggregate.NodeCount, aggregate.NodesReady, aggregate.NodesPreparing, aggregate.NodesError, aggregate.Reason, aggregate.Message, mountType); err != nil {
		return ctrl.Result{}, err
	}
	if runtimeErr != nil {
		return ctrl.Result{}, runtimeErr
	}
	if artifactNeedsRequeue || runtimeNeedsRequeue {
		return ctrl.Result{RequeueAfter: prefetchJobRequeueDelay}, nil
	}
	return ctrl.Result{RequeueAfter: checkImageAfter}, nil
}

// checkImage reports a cache whose image is gone from the registry as failed, whatever its nodes
// still have: the webhook leaves it out, since a Pod can land on a node without the image. It returns
// when to check again.
func (r *KernelCacheReconciler) checkImage(ctx context.Context, kernelCache *v1alpha1.KernelCache, config *kernelcacheconfig.KernelCacheConfig, aggregate *kernelCacheAggregate) time.Duration {
	if r.ImageProbe == nil {
		return 0
	}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	image := kernelCache.Spec.Artifact.ImageReference
	err := r.ImageProbe.Check(ctx, imageAnswerMaxAge, reader, kernelCache.Namespace, config.Registry, image)
	if !errors.Is(err, registry.ErrImageNotFound) {
		// A registry that does not answer says nothing about the image.
		return imageCheckInterval
	}
	aggregate.State = v1alpha1.KernelCacheStateError
	aggregate.NodesReady = 0
	aggregate.Reason = reasonImageNotFound
	aggregate.Message = err.Error() + lostImageAdvice
	return imageAnswerMaxAge
}

func kernelCacheNodeGroupName(kernelCache *v1alpha1.KernelCache, defaultNodeGroup string) string {
	return nodegroup.ResolveKernelCacheNodeGroupName(kernelCache, defaultNodeGroup)
}
