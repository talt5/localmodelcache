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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	kernelcachelabels "github.com/talt5/localmodelcache/pkg/kernelcache/labels"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

const (
	kernelCachePrefetchServiceAccount   = "kernel-cache-prefetcher-sa"
	kernelCachePrefetchRoleBinding      = "kernel-cache-prefetcher-rb"
	kernelCachePrefetchManagedLabel     = "internal.local.cache.ai/kernelcache-prefetcher"
	runtimeImagePrefetchJobLabel        = "internal.local.cache.ai/runtime-image-prefetch"
	runtimeImagePrefetchImageAnnotation = "internal.local.cache.ai/runtime-image"
	kernelCachePrefetchVolumeName       = "kernel-cache"
	kernelCachePrefetchMountPath        = "/mnt/kernel-cache"
	runtimeImagePrefetchVolumeName      = "runtime-image"
	runtimeImagePrefetchMountPath       = "/mnt/runtime-image"
	// Runtime image prefetch is best-effort. Bound stuck Jobs so they become terminal.
	// A later KernelCache reconcile can replace a failed Job.
	runtimeImagePrefetchActiveDeadlineSeconds int64 = 1800
	// kernelCachePrefetchActiveDeadlineSeconds ends the Jobs that cannot end by themselves, such as
	// that of a node that left the cluster. It is long enough for a large cache on a slow network.
	kernelCachePrefetchActiveDeadlineSeconds int64 = 7200
	// prefetchJobRequeueDelay is how soon to look again for a failed Job that is being deleted.
	prefetchJobRequeueDelay = 3 * time.Second
)

type imagePrefetchJobOptions struct {
	name                    string
	namespace               string
	metadata                metav1.ObjectMeta
	containerName           string
	helperImage             string
	imageReference          string
	volumeName              string
	mountPath               string
	tolerations             []corev1.Toleration
	node                    *corev1.Node
	pullSecrets             []corev1.LocalObjectReference
	ttlSecondsAfterFinished *int32
	activeDeadlineSeconds   *int64
}

func (r *KernelCacheReconciler) checkNamespace(ctx context.Context, name string) error {
	namespace := &corev1.Namespace{}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, client.ObjectKey{Name: name}, namespace); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("job namespace %q was not found; create it before using KernelCache", name)
		}
		return err
	}
	return nil
}

func (r *KernelCacheReconciler) ensurePrefetchServiceAccount(ctx context.Context, namespace string) error {
	automount := false
	desired := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
		Name:      kernelCachePrefetchServiceAccount,
		Namespace: namespace,
		Labels:    map[string]string{kernelCachePrefetchManagedLabel: "true"},
	}, AutomountServiceAccountToken: &automount}

	current := &corev1.ServiceAccount{}
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), current)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	if current.Labels[kernelCachePrefetchManagedLabel] != "true" {
		return fmt.Errorf("reserved ServiceAccount %s/%s already exists and is not managed by KernelCache", namespace, kernelCachePrefetchServiceAccount)
	}
	if current.AutomountServiceAccountToken == nil || *current.AutomountServiceAccountToken {
		return fmt.Errorf("managed ServiceAccount %s/%s must disable token automount", namespace, kernelCachePrefetchServiceAccount)
	}
	return nil
}

func (r *KernelCacheReconciler) ensureKernelCacheArtifactPrefetchJobs(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	nodeGroup *v1alpha1.KernelCacheNodeGroup,
	readyNodes *corev1.NodeList,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	needsRequeue := false
	for i := range readyNodes.Items {
		needsRequeueForNode, err := r.ensureKernelCacheArtifactPrefetchJob(ctx, kernelCache, nodeGroup, &readyNodes.Items[i], config)
		if err != nil {
			return false, err
		}
		needsRequeue = needsRequeue || needsRequeueForNode
	}
	return needsRequeue, nil
}

func (r *KernelCacheReconciler) ensureKernelCacheArtifactPrefetchJob(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	nodeGroup *v1alpha1.KernelCacheNodeGroup,
	node *corev1.Node,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	kernelCacheNode := &v1alpha1.KernelCacheNode{}
	if err := r.Get(ctx, client.ObjectKey{Name: node.Name}, kernelCacheNode); err == nil {
		cacheInfo, exists := kernelCacheNode.Status.CacheStatus[kernelCache.Namespace+"/"+kernelCache.Name]
		if !exists {
			return false, nil
		}
		if cacheInfo.State == v1alpha1.KernelCacheNodePreparationStateReady &&
			cacheInfo.ImageReference == kernelCache.Spec.Artifact.ImageReference &&
			cacheInfo.Footprints == kernelCache.Spec.Artifact.Identity.Footprints {
			return false, nil
		}
	} else if apierrors.IsNotFound(err) {
		return false, nil
	} else {
		return false, err
	}

	return r.ensureImagePrefetchJob(ctx, imagePrefetchJobOptions{
		name:                    kernelCachePrefetchJobName(kernelCache, node),
		namespace:               config.JobNamespace,
		metadata:                kernelcachelabels.ObjectMeta(kernelCache.Name, kernelCache.Namespace, node.Name),
		containerName:           "kernel-cache-prefetch",
		helperImage:             config.PrefetchImage,
		imageReference:          kernelCache.Spec.Artifact.ImageReference,
		volumeName:              kernelCachePrefetchVolumeName,
		mountPath:               kernelCachePrefetchMountPath,
		tolerations:             localmodelcache.ValidTolerations(nodeGroup.Spec.Tolerations),
		node:                    node,
		pullSecrets:             prefetchPullSecrets(config),
		ttlSecondsAfterFinished: kernelCacheJobTTL(config),
		activeDeadlineSeconds:   ptr.To(kernelCachePrefetchActiveDeadlineSeconds),
	})
}

func (r *KernelCacheReconciler) ensureRuntimeImagePrefetchJobs(
	ctx context.Context,
	kernelCache *v1alpha1.KernelCache,
	nodeGroup *v1alpha1.KernelCacheNodeGroup,
	readyNodes *corev1.NodeList,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	runtimeImage := runtimeImageForKernelCache(kernelCache)
	if !config.RuntimeImagePrefetch.Enabled || runtimeImage == "" || isIneligibleRuntimeImageReference(runtimeImage) {
		return false, nil
	}
	needsRequeue := false
	var result error
	tolerations := localmodelcache.ValidTolerations(nodeGroup.Spec.Tolerations)
	for i := range readyNodes.Items {
		needsRequeueForNode, err := r.ensureRuntimeImagePrefetchJob(ctx, runtimeImage, tolerations, &readyNodes.Items[i], config)
		if needsRequeueForNode {
			needsRequeue = true
		}
		if err != nil {
			result = errors.Join(result, err)
		}
	}
	return needsRequeue, result
}

func (r *KernelCacheReconciler) ensureRuntimeImagePrefetchJob(
	ctx context.Context,
	runtimeImage string,
	tolerations []corev1.Toleration,
	node *corev1.Node,
	config *kernelcacheconfig.KernelCacheConfig,
) (bool, error) {
	metadata := metav1.ObjectMeta{
		Labels: map[string]string{
			runtimeImagePrefetchJobLabel: "true",
		},
		Annotations: map[string]string{
			runtimeImagePrefetchImageAnnotation:         runtimeImage,
			kernelcachelabels.KernelCacheNodeAnnotation: node.Name,
		},
	}
	return r.ensureImagePrefetchJob(ctx, imagePrefetchJobOptions{
		name:                    runtimeImagePrefetchJobName(runtimeImage, node, tolerations),
		namespace:               config.JobNamespace,
		metadata:                metadata,
		containerName:           "runtime-image-prefetch",
		helperImage:             config.PrefetchImage,
		imageReference:          runtimeImage,
		volumeName:              runtimeImagePrefetchVolumeName,
		mountPath:               runtimeImagePrefetchMountPath,
		tolerations:             tolerations,
		node:                    node,
		pullSecrets:             prefetchPullSecrets(config),
		ttlSecondsAfterFinished: runtimeImagePrefetchJobTTL(config),
		activeDeadlineSeconds:   ptr.To(runtimeImagePrefetchActiveDeadlineSeconds),
	})
}

// ensureImagePrefetchJob creates a prefetch Job, and replaces one that failed. It reports whether to
// come back soon, since a Job that is being deleted still has the name.
func (r *KernelCacheReconciler) ensureImagePrefetchJob(ctx context.Context, options imagePrefetchJobOptions) (bool, error) {
	job := &batchv1.Job{}
	err := r.Get(ctx, client.ObjectKey{Name: options.name, Namespace: options.namespace}, job)
	if apierrors.IsNotFound(err) {
		err := r.Create(ctx, buildImagePrefetchJob(options))
		if apierrors.IsAlreadyExists(err) {
			return true, nil
		}
		return false, err
	}
	if err != nil {
		return false, err
	}
	if !job.DeletionTimestamp.IsZero() {
		return true, nil
	}
	for _, condition := range job.Status.Conditions {
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
			uid := job.UID
			if err := r.Delete(ctx, job, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
				return false, err
			}
			return true, nil
		}
	}
	return false, nil
}

func buildImagePrefetchJob(options imagePrefetchJobOptions) *batchv1.Job {
	automount := false
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: options.name, Namespace: options.namespace,
			Labels: options.metadata.Labels, Annotations: options.metadata.Annotations,
		},
		Spec: batchv1.JobSpec{
			TTLSecondsAfterFinished: options.ttlSecondsAfterFinished,
			ActiveDeadlineSeconds:   options.activeDeadlineSeconds,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: options.metadata.Labels, Annotations: options.metadata.Annotations},
				Spec: corev1.PodSpec{
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           kernelCachePrefetchServiceAccount,
					AutomountServiceAccountToken: &automount,
					ImagePullSecrets:             options.pullSecrets,
					NodeSelector:                 map[string]string{"kubernetes.io/hostname": nodeHostname(options.node)},
					Tolerations:                  append([]corev1.Toleration(nil), options.tolerations...),
					Containers: []corev1.Container{{
						Name:            options.containerName,
						Image:           options.helperImage,
						ImagePullPolicy: corev1.PullIfNotPresent,
						Command:         []string{"/bin/sh", "-c", "test -d " + options.mountPath},
						VolumeMounts:    []corev1.VolumeMount{{Name: options.volumeName, MountPath: options.mountPath, ReadOnly: true}},
					}},
					Volumes: []corev1.Volume{{Name: options.volumeName, VolumeSource: corev1.VolumeSource{
						Image: &corev1.ImageVolumeSource{Reference: options.imageReference, PullPolicy: corev1.PullIfNotPresent},
					}}},
				},
			},
		},
	}
}

// prefetchPullSecrets returns the pull secret in the job namespace with which the nodes pull for the
// prefetch Jobs, for auth type pullSecret.
func prefetchPullSecrets(config *kernelcacheconfig.KernelCacheConfig) []corev1.LocalObjectReference {
	if config.Registry.Auth.Type != kernelcacheconfig.KernelCacheRegistryAuthTypePullSecret {
		return nil
	}
	return []corev1.LocalObjectReference{{Name: config.Registry.Auth.PullSecretName}}
}

func kernelCachePrefetchJobName(kernelCache *v1alpha1.KernelCache, node *corev1.Node) string {
	key := kernelCache.Namespace + "/" + kernelCache.Name + "/" + kernelCache.Spec.Artifact.ImageReference + "/" + node.Name
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("kc-%s-%s-%s", readableJobNamePart(kernelCache.Name, 24), readableJobNamePart(node.Name, 18), hex.EncodeToString(hash[:])[:16])
}

func runtimeImagePrefetchJobName(runtimeImage string, node *corev1.Node, tolerations []corev1.Toleration) string {
	key := string(node.UID) + "/" + runtimeImage + "/" + runtimeImagePrefetchTolerationKey(tolerations)
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("kc-runtime-%s-%s", readableJobNamePart(node.Name, 34), hex.EncodeToString(hash[:])[:16])
}

func runtimeImagePrefetchTolerationKey(tolerations []corev1.Toleration) string {
	canonical := append([]corev1.Toleration(nil), tolerations...)
	sort.Slice(canonical, func(i, j int) bool {
		return tolerationKey(canonical[i]) < tolerationKey(canonical[j])
	})
	keys := make([]string, len(canonical))
	for i := range canonical {
		keys[i] = tolerationKey(canonical[i])
	}
	return strings.Join(keys, "\x01")
}

func tolerationKey(toleration corev1.Toleration) string {
	tolerationSeconds := ""
	if toleration.TolerationSeconds != nil {
		tolerationSeconds = strconv.FormatInt(*toleration.TolerationSeconds, 10)
	}
	return strings.Join([]string{toleration.Key, string(toleration.Operator), toleration.Value, string(toleration.Effect), tolerationSeconds}, "\x00")
}

func runtimeImageForKernelCache(kernelCache *v1alpha1.KernelCache) string {
	return strings.TrimSpace(kernelCache.Spec.Artifact.Identity.Factors[cacheidentity.RuntimeImageFactor])
}

func isIneligibleRuntimeImageReference(image string) bool {
	ref, err := name.ParseReference(image)
	return err != nil || ref.Identifier() == "latest"
}

func readableJobNamePart(value string, maxLength int) string {
	value = strings.ReplaceAll(strings.ToLower(value), ".", "-")
	if len(value) > maxLength {
		value = value[:maxLength]
	}
	value = strings.Trim(value, "-.")
	if value == "" {
		return "unknown"
	}
	return value
}

func kernelCacheJobTTL(config *kernelcacheconfig.KernelCacheConfig) *int32 {
	if config.JobTTLSecondsAfterFinished != nil {
		return config.JobTTLSecondsAfterFinished
	}
	ttl := kernelcacheconfig.DefaultKernelCacheJobTTLSeconds
	return &ttl
}

func runtimeImagePrefetchJobTTL(config *kernelcacheconfig.KernelCacheConfig) *int32 {
	if config.RuntimeImagePrefetch.JobTTLSecondsAfterFinished != nil {
		return config.RuntimeImagePrefetch.JobTTLSecondsAfterFinished
	}
	ttl := kernelcacheconfig.DefaultKernelCacheRuntimeImagePrefetchJobTTLSeconds
	return &ttl
}

func nodeHostname(node *corev1.Node) string {
	if hostname := node.Labels["kubernetes.io/hostname"]; hostname != "" {
		return hostname
	}
	return node.Name
}
