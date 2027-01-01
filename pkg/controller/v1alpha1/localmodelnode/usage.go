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
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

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

// foundModelGracePeriod is how long the node agent keeps a complete folder that it found on a new
// LocalModelNode and that the spec does not list, while the controller decides whether to take it
// back.
var foundModelGracePeriod = 10 * time.Minute

// usageReport is what the node agent learned about the Pods on its node.
type usageReport struct {
	// inUse are the models that Pods on the node use, as far as it can tell.
	inUse sets.Set[string]
	// complete is false when it could not tell which models some Pods use.
	complete bool
	// waiting are the Pods on the node that have not started, by the models they mount.
	waiting map[string][]*corev1.Pod
}

// mayBeInUse reports whether a Pod on the node may use the model: always while the report is not
// complete.
func (r usageReport) mayBeInUse(storageKey string) bool {
	return !r.complete || r.inUse.Has(storageKey)
}

// recordUsage counts the Pods on the node that use each model, and writes it into the status of
// the LocalModelNode, which the caller then stores.
//
// A Pod uses a model while it has not finished and mounts a claim of a volume of the model's
// folder, or of a folder inside it, whether the controller created the claim or a user did. A claim
// that the node agent cannot read leaves the report incomplete and returns an error: the counts do
// not drop then, and usageObservedTime is unset, so that the controller evicts nothing from the node.
func (c *LocalModelNodeReconciler) recordUsage(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, now metav1.Time) (usageReport, error) {
	var errs []error
	counts, pending := map[string]int32{}, map[string]int32{}
	roots, err := c.nodeGroupRoots(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	pods := &corev1.PodList{}
	if err == nil {
		if err := c.List(ctx, pods); err != nil {
			errs = append(errs, fmt.Errorf("list Pods: %w", err))
		}
	}

	onNode := sets.New[string]()
	for i := range localModelNode.Spec.LocalModels {
		onNode.Insert(localModelNode.Spec.LocalModels[i].StorageKey())
	}
	known := onNode.Clone()
	for _, use := range localModelNode.Status.ModelUsage {
		known.Insert(use.StorageKey)
	}

	seen := sets.New[types.UID]()
	waiting := map[string][]*corev1.Pod{}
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
			folder, err := c.folderOfClaim(ctx, pod, volume.PersistentVolumeClaim.ClaimName, roots, known)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if folder.ok {
				keys.Insert(folder.storageKey)
			}
		}
		for key := range keys {
			counts[key]++
			if podPending(pod) {
				pending[key]++
				if pod.DeletionTimestamp.IsZero() {
					waiting[key] = append(waiting[key], pod)
				}
			}
		}
	}
	for claim := range c.claimFolders {
		if !seen.Has(claim.pod) {
			delete(c.claimFolders, claim)
		}
	}

	complete := len(errs) == 0
	usage := nextUsage(localModelNode.Status.ModelUsage, counts, pending, onNode, complete, now)
	if !equality.Semantic.DeepEqual(usage, localModelNode.Status.ModelUsage) || localModelNode.Status.UsageObservedTime == nil {
		localModelNode.Status.ModelUsage = usage
		localModelNode.Status.UsageObservedTime = &now
	}
	if !complete {
		localModelNode.Status.UsageObservedTime = nil
	}
	report := usageReport{inUse: sets.New[string](), complete: complete, waiting: waiting}
	for _, use := range usage {
		if use.InUse() {
			report.inUse.Insert(use.StorageKey)
		}
	}
	return report, errors.Join(errs...)
}

// nextUsage returns the usage to report, given the last report and the Pods that use each model
// now, and how many of them have not started. A use starts when the first Pod mounts a model and
// ends when the last one stops. A model that is off the node and that no Pod uses is no longer
// reported. An incomplete count only raises the last report: a Pod whose claim the node agent
// could not read may still use the model.
func nextUsage(previous []v1alpha1.ModelUsage, pods, pending map[string]int32, onNode sets.Set[string], complete bool, now metav1.Time) []v1alpha1.ModelUsage {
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
		count, waiting := pods[key], pending[key]
		if !complete {
			count, waiting = max(count, use.Pods), max(waiting, use.PendingPods)
		}
		switch {
		case count > 0 && use.Pods == 0:
			use.UseCount++
		case count == 0 && use.Pods > 0:
			stopped := now
			use.LastUsedTime = &stopped
		}
		use.Pods, use.PendingPods = count, waiting
		if count == 0 && !onNode.Has(key) {
			continue
		}
		next = append(next, use)
	}
	slices.SortFunc(next, func(a, b v1alpha1.ModelUsage) int { return cmp.Compare(a.StorageKey, b.StorageKey) })
	return next
}

// neverReported reports whether a node agent has never told which models are on the disk of a
// LocalModelNode, as after its node registered again. While the disk of the models is missing, the
// agent reports only the Pods that use models.
func neverReported(status *v1alpha1.LocalModelNodeStatus) bool {
	return status.UsageObservedTime == nil && len(status.ModelStatus) == 0 && len(status.FoundModels) == 0 &&
		(len(status.ModelUsage) == 0 || status.ModelDiskMissing())
}

// recordFound writes into the status the complete folders on the disk that the spec does not list
// and that the node agent keeps for now, and returns the folders not to delete: those, and those
// that Pods use.
//
// The controller takes such a folder back when a cache of the node's groups has it. Those found on a
// new LocalModelNode, as after its node registered again, are kept while the controller decides;
// those that Pods use, while they do.
func (c *LocalModelNodeReconciler) recordFound(localModelNode *v1alpha1.LocalModelNode, report usageReport, fresh bool, now metav1.Time) (sets.Set[string], error) {
	entries, err := fsHelper.getModelFolders()
	if err != nil {
		return nil, err
	}
	inSpec := sets.New[string]()
	for i := range localModelNode.Spec.LocalModels {
		inSpec.Insert(localModelNode.Spec.LocalModels[i].StorageKey())
	}
	unlisted := sets.New[string]()
	for _, entry := range entries {
		if entry.IsDir() && !inSpec.Has(entry.Name()) {
			unlisted.Insert(entry.Name())
		}
	}
	localModelNode.Status.FoundModels = nextFound(localModelNode.Status.FoundModels, unlisted, report.inUse, fresh, now)
	keep := report.inUse.Clone()
	for _, found := range localModelNode.Status.FoundModels {
		keep.Insert(found.StorageKey)
	}
	return keep, nil
}

// nextFound returns the folders that the spec does not list and that the node agent keeps: those
// that Pods use, all of them on a new LocalModelNode, and those it found on one for the grace period.
func nextFound(previous []v1alpha1.FoundModel, unlisted, inUse sets.Set[string], fresh bool, now metav1.Time) []v1alpha1.FoundModel {
	foundAt := make(map[string]metav1.Time, len(previous))
	for _, found := range previous {
		foundAt[found.StorageKey] = found.FoundTime
	}
	var next []v1alpha1.FoundModel
	for _, key := range sets.List(unlisted) {
		at, had := foundAt[key]
		if !inUse.Has(key) && !fresh && (!had || now.Sub(at.Time) >= foundModelGracePeriod) {
			continue
		}
		if !had {
			at = now
		}
		next = append(next, v1alpha1.FoundModel{StorageKey: key, FoundTime: at})
	}
	return next
}

// withUndeleted returns the found folders to report when some may not have been deleted: those that
// the node agent keeps, and those of its last report that it no longer keeps but that are still on
// the disk.
func withUndeleted(localModelNode *v1alpha1.LocalModelNode, previous []v1alpha1.FoundModel) []v1alpha1.FoundModel {
	next := slices.Clone(localModelNode.Status.FoundModels)
	reported := sets.New[string]()
	for i := range next {
		reported.Insert(next[i].StorageKey)
	}
	for i := range localModelNode.Spec.LocalModels {
		reported.Insert(localModelNode.Spec.LocalModels[i].StorageKey())
	}
	for _, found := range previous {
		folder, err := fsHelper.hasModelFolder(found.StorageKey)
		left, leftErr := fsHelper.hasStagedModel(removedModel(found.StorageKey))
		gone := !folder && !left && err == nil && leftErr == nil
		if !gone && !reported.Has(found.StorageKey) {
			next = append(next, found)
		}
	}
	slices.SortFunc(next, func(a, b v1alpha1.FoundModel) int { return cmp.Compare(a.StorageKey, b.StorageKey) })
	return next
}

// nextCheck returns when the node agent looks at its node again: after the regular interval, or
// when the grace period of a folder it found ends, if that is sooner.
func nextCheck(found []v1alpha1.FoundModel, now time.Time) time.Duration {
	next := reconcilationFreqency
	for _, model := range found {
		if wait := model.FoundTime.Add(foundModelGracePeriod).Sub(now); wait > 0 && wait < next {
			next = wait
		}
	}
	return next
}

// folderOfClaim returns the model folder that a claim of a Pod exposes. A claim that is missing or
// not bound yet exposes none for now, and is looked up again.
//
// Model folders are below the roots, the paths of the node groups. The known models of the node
// are found below any path, since their node group may have been deleted.
func (c *LocalModelNodeReconciler) folderOfClaim(ctx context.Context, pod *corev1.Pod, claimName string, roots []string, known sets.Set[string]) (claimFolder, error) {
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
	if !folder.ok {
		folder = knownFolder(nodePath, known)
	}
	if c.claimFolders == nil {
		c.claimFolders = map[podClaim]claimFolder{}
	}
	c.claimFolders[key] = folder
	return folder, nil
}

// knownFolder returns the folder of a known model that a node path is, or is inside of. Storage
// keys are hashes, so nothing else has their names.
func knownFolder(nodePath string, known sets.Set[string]) claimFolder {
	names := strings.Split(nodePath, "/")
	for i := 1; i < len(names); i++ {
		if names[i-1] == "models" && known.Has(names[i]) {
			return claimFolder{storageKey: names[i], ok: true}
		}
	}
	return claimFolder{}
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

// podPending reports whether a Pod has not started yet.
func podPending(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodPending || pod.Status.Phase == ""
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
			return mountsClaims(newPod) && (podFinished(oldPod) != podFinished(newPod) || podPending(oldPod) != podPending(newPod) ||
				oldPod.Spec.NodeName != newPod.Spec.NodeName)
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
