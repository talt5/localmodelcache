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
	"fmt"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/nodegroup"
)

// KernelCacheReconciler prepares KernelCache artifacts on the selected nodes
// and reconciles the shared prefetch authorization used by those artifacts.
type KernelCacheReconciler struct {
	client.Client
	Reader                     client.Reader
	Log                        logr.Logger
	Recorder                   events.EventRecorder
	prefetchAuthorizationMutex sync.Mutex
}

const (
	kernelCacheReadyConditionType    = "Ready"
	reasonNodeGroupNotFound          = "NodeGroupNotFound"
	reasonNoMatchingNodes            = "NoMatchingNodes"
	reasonNoNodeWithGPUModel         = "NoNodeWithGPUModel"
	reasonNoNodeWithCPUModel         = "NoNodeWithCPUModel"
	reasonNoReadyNodes               = "NoReadyNodes"
	reasonConfigError                = "ConfigError"
	reasonFeatureDisabled            = "FeatureDisabled"
	reasonVerificationFailed         = "VerificationFailed"
	reasonTargetMismatch             = "TargetMismatch"
	reasonVerifierUnavailable        = "VerifierUnavailable"
	reasonRegistryUnavailable        = "RegistryUnavailable"
	reasonStorageError               = "StorageError"
	reasonWaitingForPreparation      = "WaitingForPreparation"
	reasonPreparing                  = "Preparing"
	reasonCacheReady                 = "CacheReady"
	reasonPreparationFailed          = "PreparationFailed"
	runtimeImagePrefetchRequeueDelay = 3 * time.Second
	// verificationRetryDelay is how soon a cache is checked again when the check could not be made,
	// usually because the registry is down. The rate limiter would back off to about 16 minutes,
	// and the cache would stay unusable that long after the registry is back.
	verificationRetryDelay = time.Minute
	// failedVerificationRetryDelay is how soon a cache is checked again whose signature is missing
	// or not trusted: somebody may have signed it since, or changed the trust bundle.
	failedVerificationRetryDelay = 10 * time.Minute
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
		if err := r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, 0, verification.Reason, verification.Message, mountType); err != nil {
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
	if err := r.ensureKernelCacheArtifactPrefetchJobs(ctx, kernelCache, nodeGroup, readyNodes, config); err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	needsRequeue, runtimeErr := r.ensureRuntimeImagePrefetchJobs(ctx, kernelCache, nodeGroup, readyNodes, config)
	if runtimeErr != nil {
		r.Log.Error(runtimeErr, "Unable to prefetch runtime image", "kernelCache", client.ObjectKeyFromObject(kernelCache))
		if r.Recorder != nil {
			r.Recorder.Eventf(kernelCache, nil, corev1.EventTypeWarning, "RuntimeImagePrefetchFailed", "PrefetchRuntimeImage", "%v", runtimeErr)
		}
	}

	aggregate, err := r.aggregateKernelCacheStatus(ctx, kernelCache, readyNodes)
	if err != nil {
		return storageErrorRetry, r.updateStatus(ctx, kernelCache, v1alpha1.KernelCacheStateError, len(readyNodes.Items), reasonStorageError, err.Error(), mountType)
	}
	if err := r.updateStatusWithCounts(ctx, kernelCache, aggregate.State, aggregate.NodeCount, aggregate.NodesReady, aggregate.NodesPreparing, aggregate.NodesError, aggregate.Reason, aggregate.Message, mountType); err != nil {
		return ctrl.Result{}, err
	}
	if runtimeErr != nil {
		return ctrl.Result{}, runtimeErr
	}
	if needsRequeue {
		return ctrl.Result{RequeueAfter: runtimeImagePrefetchRequeueDelay}, nil
	}
	return ctrl.Result{}, nil
}

func kernelCacheNodeGroupName(kernelCache *v1alpha1.KernelCache, defaultNodeGroup string) string {
	return nodegroup.ResolveKernelCacheNodeGroupName(kernelCache, defaultNodeGroup)
}
