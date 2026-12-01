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

package localmodelnode

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

// podClaim is a claim that a Pod mounts. A Pod keeps its claims for its life, so the model folder
// of each is looked up once.
type podClaim struct {
	pod   types.UID
	claim string
}

// claimFolder is the model folder that a claim exposes, if any.
type claimFolder struct {
	storageKey string
	ok         bool
}

// recordUsage counts the Pods on the node that use each model, and writes it into the status of
// the LocalModelNode, which the caller then stores. It returns the storage keys of the models in
// use, whose folders must stay.
//
// A Pod uses a model while it has not finished and mounts a claim of a volume of the model's
// folder, or of a folder inside it, whether the controller created the claim or a user did.
func (c *LocalModelNodeReconciler) recordUsage(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, now metav1.Time) (sets.Set[string], error) {
	roots, err := c.nodeGroupRoots(ctx)
	if err != nil {
		return nil, err
	}
	pods := &corev1.PodList{}
	if err := c.List(ctx, pods); err != nil {
		return nil, fmt.Errorf("list Pods: %w", err)
	}

	counts := map[string]int32{}
	seen := sets.New[types.UID]()
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.Spec.NodeName != nodeName || podFinished(pod) {
			continue
		}
		seen.Insert(pod.UID)
		keys := sets.New[string]()
		for _, volume := range pod.Spec.Volumes {
			if volume.PersistentVolumeClaim == nil {
				continue
			}
			folder, err := c.folderOfClaim(ctx, pod, volume.PersistentVolumeClaim.ClaimName, roots)
			if err != nil {
				return nil, err
			}
			if folder.ok {
				keys.Insert(folder.storageKey)
			}
		}
		for key := range keys {
			counts[key]++
		}
	}
	for claim := range c.claimFolders {
		if !seen.Has(claim.pod) {
			delete(c.claimFolders, claim)
		}
	}

	onNode := sets.New[string]()
	for i := range localModelNode.Spec.LocalModels {
		onNode.Insert(localModelNode.Spec.LocalModels[i].StorageKey())
	}
	usage := nextUsage(localModelNode.Status.ModelUsage, counts, onNode, now)
	if !equality.Semantic.DeepEqual(usage, localModelNode.Status.ModelUsage) || localModelNode.Status.UsageObservedTime == nil {
		localModelNode.Status.ModelUsage = usage
		localModelNode.Status.UsageObservedTime = &now
	}
	inUse := sets.New[string]()
	for key, count := range counts {
		if count > 0 {
			inUse.Insert(key)
		}
	}
	return inUse, nil
}

// nextUsage returns the usage to report, given the last report and the Pods that use each model
// now. A use starts when the first Pod mounts a model and ends when the last one stops. A model that
// is off the node and that no Pod uses is no longer reported.
func nextUsage(previous []v1alpha1.ModelUsage, pods map[string]int32, onNode sets.Set[string], now metav1.Time) []v1alpha1.ModelUsage {
	byKey := make(map[string]v1alpha1.ModelUsage, len(previous)+len(pods))
	for _, use := range previous {
		byKey[use.StorageKey] = use
	}
	for key := range pods {
		if _, ok := byKey[key]; !ok {
			byKey[key] = v1alpha1.ModelUsage{StorageKey: key}
		}
	}
	var next []v1alpha1.ModelUsage
	for key, use := range byKey {
		count := pods[key]
		switch {
		case count > 0 && use.Pods == 0:
			use.UseCount++
		case count == 0 && use.Pods > 0:
			stopped := now
			use.LastUsedTime = &stopped
		}
		use.Pods = count
		if count == 0 && !onNode.Has(key) {
			continue
		}
		next = append(next, use)
	}
	slices.SortFunc(next, func(a, b v1alpha1.ModelUsage) int { return cmp.Compare(a.StorageKey, b.StorageKey) })
	return next
}

// folderOfClaim returns the model folder that a claim of a Pod exposes. A claim that is missing or
// not bound yet exposes none for now, and is looked up again.
func (c *LocalModelNodeReconciler) folderOfClaim(ctx context.Context, pod *corev1.Pod, claimName string, roots []string) (claimFolder, error) {
	key := podClaim{pod: pod.UID, claim: claimName}
	if folder, ok := c.claimFolders[key]; ok {
		return folder, nil
	}
	claim := &corev1.PersistentVolumeClaim{}
	if err := c.APIReader.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: claimName}, claim); apierrors.IsNotFound(err) {
		return claimFolder{}, nil
	} else if err != nil {
		return claimFolder{}, fmt.Errorf("get claim %s/%s: %w", pod.Namespace, claimName, err)
	}
	if claim.Spec.VolumeName == "" {
		return claimFolder{}, nil
	}
	volume := &corev1.PersistentVolume{}
	if err := c.APIReader.Get(ctx, types.NamespacedName{Name: claim.Spec.VolumeName}, volume); apierrors.IsNotFound(err) {
		return claimFolder{}, nil
	} else if err != nil {
		return claimFolder{}, fmt.Errorf("get volume %s: %w", claim.Spec.VolumeName, err)
	}
	folder := claimFolder{}
	nodePath := localmodelcache.NodePath(volume.Spec.PersistentVolumeSource)
	for _, root := range roots {
		if storageKey, ok := localmodelcache.ModelFolder(nodePath, root); ok {
			folder = claimFolder{storageKey: storageKey, ok: true}
			break
		}
	}
	if c.claimFolders == nil {
		c.claimFolders = map[podClaim]claimFolder{}
	}
	c.claimFolders[key] = folder
	return folder, nil
}

// nodeGroupRoots returns the node paths of the node groups, under which the model folders are.
func (c *LocalModelNodeReconciler) nodeGroupRoots(ctx context.Context) ([]string, error) {
	nodeGroups := &v1alpha1.LocalModelNodeGroupList{}
	if err := c.List(ctx, nodeGroups); err != nil {
		return nil, err
	}
	roots := sets.New[string]()
	for i := range nodeGroups.Items {
		if root := localmodelcache.NodePath(nodeGroups.Items[i].Spec.PersistentVolumeSpec.PersistentVolumeSource); root != "" {
			roots.Insert(root)
		}
	}
	return sets.List(roots), nil
}

// podFinished reports whether a Pod no longer reads its volumes, as pvc-protection counts it.
func podFinished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed
}

// mountsClaims reports whether a Pod mounts a claim, through which it may use a model.
func mountsClaims(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.Volumes, func(volume corev1.Volume) bool { return volume.PersistentVolumeClaim != nil })
}

// podUseChangedPredicate passes the events of Pods that mount claims and start, finish or go away.
func podUseChangedPredicate() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return mountsClaims(e.Object.(*corev1.Pod)) },
		DeleteFunc: func(e event.DeleteEvent) bool { return mountsClaims(e.Object.(*corev1.Pod)) },
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, newPod := e.ObjectOld.(*corev1.Pod), e.ObjectNew.(*corev1.Pod)
			return mountsClaims(newPod) && (podFinished(oldPod) != podFinished(newPod) || oldPod.Spec.NodeName != newPod.Spec.NodeName)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// StripPod keeps what the node agent reads of a Pod, so that its cache stays small: its name,
// node, volumes and phase.
func StripPod(obj any) (any, error) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return obj, nil
	}
	stripped := &corev1.Pod{
		TypeMeta: pod.TypeMeta,
		ObjectMeta: metav1.ObjectMeta{
			Name: pod.Name, Namespace: pod.Namespace, UID: pod.UID, ResourceVersion: pod.ResourceVersion,
			DeletionTimestamp: pod.DeletionTimestamp,
		},
		Spec:   corev1.PodSpec{NodeName: pod.Spec.NodeName},
		Status: corev1.PodStatus{Phase: pod.Status.Phase},
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.PersistentVolumeClaim != nil {
			stripped.Spec.Volumes = append(stripped.Spec.Volumes, corev1.Volume{
				Name:         volume.Name,
				VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: volume.PersistentVolumeClaim.DeepCopy()},
			})
		}
	}
	return stripped, nil
}
