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

package reconcilers

import (
	"cmp"
	"context"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	controllerutils "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/utils"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
	"github.com/talt5/localmodelcache/pkg/utils"
)

// NodeModelsReconciler writes the spec of each LocalModelNode: the models its node must hold.
//
// A node holds the pinned models of its node groups, and the other models that Pods on it use or
// used, as far as each group's storageLimit allows. It evicts the models that no Pod on it uses to
// make room, by the group's policy (localmodelcache.PlanNode).
//
// It rebuilds the whole list from the caches and node groups every time, because the node agent
// deletes the folder of every model the list leaves out. A list edited one model at a time could
// lose a model to a concurrent write, keep a deleted one, or come back with a single model after
// the LocalModelNode was deleted. Nothing else may write it.
type NodeModelsReconciler struct {
	client.Client
	APIReader client.Reader
	Recorder  events.EventRecorder
	Log       logr.Logger
}

func (c *NodeModelsReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Read the LocalModelNode before the caches. The patch below fails if the object has changed
	// since this read, so a list built from older caches never replaces a newer one.
	localModelNode := &v1alpha1.LocalModelNode{}
	err := c.Get(ctx, req.NamespacedName, localModelNode)
	if client.IgnoreNotFound(err) != nil {
		return ctrl.Result{}, err
	}
	exists := err == nil

	node := &corev1.Node{}
	if err := c.Get(ctx, req.NamespacedName, node); apierr.IsNotFound(err) {
		if !exists {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, c.deleteForRemovedNode(ctx, localModelNode)
	} else if err != nil {
		return ctrl.Result{}, err
	}

	nodeGroups := &v1alpha1.LocalModelNodeGroupList{}
	if err := c.List(ctx, nodeGroups); err != nil {
		return ctrl.Result{}, err
	}
	caches, err := listNodeLocalCaches(ctx, c.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	var current *v1alpha1.LocalModelNode
	if exists {
		current = localModelNode
	}
	groups := groupsOfNode(c.Log, nodeGroups.Items, node)
	placement := placeModels(groups, caches, current)
	models := placement.models

	switch {
	// A node of a group gets its LocalModelNode even without models: its node agent reports there
	// the Pods that need one.
	case !exists && len(models) == 0 && len(groups) == 0:
	case !exists:
		c.Log.Info("Creating LocalModelNode", "node", req.Name, "models", len(models))
		if err := c.Create(ctx, &v1alpha1.LocalModelNode{
			ObjectMeta: metav1.ObjectMeta{Name: req.Name},
			Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: models},
		}); err != nil {
			return ctrl.Result{}, err
		}
		c.recordEvictions(node, placement, caches)
	case !equality.Semantic.DeepEqual(localModelNode.Spec.LocalModels, models):
		c.Log.Info("Updating LocalModelNode", "node", req.Name, "models", len(models), "before", len(localModelNode.Spec.LocalModels))
		patch := client.MergeFromWithOptions(localModelNode.DeepCopy(), client.MergeFromWithOptimisticLock{})
		localModelNode.Spec.LocalModels = models
		if err := c.Patch(ctx, localModelNode, patch); err != nil {
			return ctrl.Result{}, err
		}
		c.recordEvictions(node, placement, caches)
	}
	c.recordWaiting(node, placement, caches)
	return ctrl.Result{}, nil
}

// deleteForRemovedNode deletes the LocalModelNode of a node that left the cluster, and with it
// the download Jobs it owns. If the node returns, the new LocalModelNode lists its models again.
func (c *NodeModelsReconciler) deleteForRemovedNode(ctx context.Context, localModelNode *v1alpha1.LocalModelNode) error {
	// The Node informer may lag behind the LocalModelNode informer.
	err := c.APIReader.Get(ctx, types.NamespacedName{Name: localModelNode.Name}, &corev1.Node{})
	if !apierr.IsNotFound(err) {
		return err
	}
	c.Log.Info("Deleting LocalModelNode of a removed node", "node", localModelNode.Name)
	return client.IgnoreNotFound(c.Delete(ctx, localModelNode, client.Preconditions{UID: &localModelNode.UID}))
}

// placement is what NodeModelsReconciler decides for a node.
type placement struct {
	// models is the next spec of the node's LocalModelNode.
	models []v1alpha1.LocalModelInfo
	// groups are the plans of the node's groups, by group name.
	groups []groupPlan
	// observed is false while the node agent does not report the Pods that use its models.
	observed bool
	// withoutDisk is true while the disk of the node's models is not mounted.
	withoutDisk bool
	// usage is what the node agent reports about the use of each model.
	usage map[string]v1alpha1.ModelUsage
}

// groupPlan is the plan of one node group of a node.
type groupPlan struct {
	group  *v1alpha1.LocalModelNodeGroup
	models []localmodelcache.GroupModel
	plan   localmodelcache.NodePlan
}

// placeModels decides which models a node holds, given the node groups it is in, ordered by name,
// all caches, and its LocalModelNode, which is nil before it has one.
//
// Each cache counts in the first of its node groups that the node is in. A node that left a node
// group, for example because its label was removed, keeps the models it already has for that group
// until their cache is deleted or no longer names it: Pods that started before may still read the
// files. It drops those it does not have, so that its node agent can leave, unless a Pod waits for
// them.
func placeModels(nodeGroups []*v1alpha1.LocalModelNodeGroup, caches []LocalModelParams, localModelNode *v1alpha1.LocalModelNode) placement {
	node := localmodelcache.NodeState(localModelNode)
	heldFor := map[types.NamespacedName]string{}
	if localModelNode != nil {
		for i := range localModelNode.Spec.LocalModels {
			model := &localModelNode.Spec.LocalModels[i]
			heldFor[types.NamespacedName{Namespace: model.Namespace, Name: model.ModelName}] = model.NodeGroup
		}
	}
	inGroup := func(name string) bool {
		return slices.ContainsFunc(nodeGroups, func(group *v1alpha1.LocalModelNodeGroup) bool { return group.Name == name })
	}

	// The caches each group counts, and the group each cache counts in on the node.
	usages := make([]localmodelcache.CacheUsage, 0, len(caches))
	for i := range caches {
		usage := caches[i].Usage
		usage.Cache, usage.SourceModelUri, usage.StorageKey = caches[i].key(), caches[i].SourceModelUri, caches[i].storageKey()
		usage.NodeGroups = caches[i].NodeGroups
		usages = append(usages, usage)
	}
	counted := localmodelcache.CountedOnNode(usages, inGroup)
	groupOf := map[types.NamespacedName]string{}
	for group, usages := range counted {
		for i := range usages {
			groupOf[usages[i].Cache] = group
		}
	}
	for i := range caches {
		cache := &caches[i]
		if _, ok := groupOf[cache.key()]; ok {
			continue
		}
		if group, ok := heldFor[cache.key()]; ok && slices.Contains(cache.NodeGroups, group) && hasModel(localModelNode, cache) {
			groupOf[cache.key()] = group
		}
	}

	result := placement{
		observed: node.Observed, usage: node.Usage,
		withoutDisk: localModelNode != nil && localModelNode.Status.ModelDiskMissing(),
	}
	kept := map[string]sets.Set[string]{}
	for _, group := range nodeGroups {
		models := localmodelcache.GroupModels(counted[group.Name], group.Name)
		plan := localmodelcache.PlanNode(group.Spec.StorageLimit, group.Spec.GetEvictionPolicy(), models, node)
		kept[group.Name] = sets.New(plan.Kept...)
		result.groups = append(result.groups, groupPlan{group: group, models: models, plan: plan})
	}

	// Never nil: the API requires the list to be present.
	result.models = []v1alpha1.LocalModelInfo{}
	for i := range caches {
		cache := &caches[i]
		group, ok := groupOf[cache.key()]
		if !ok {
			continue
		}
		if keys, planned := kept[group]; !planned || keys.Has(cache.storageKey()) {
			result.models = append(result.models, cache.modelInfo(group))
		}
	}
	return result
}

// hasModel reports whether the node has the model of a cache that it lists or is downloading it, or a
// Pod there uses it.
func hasModel(localModelNode *v1alpha1.LocalModelNode, cache *LocalModelParams) bool {
	status, _ := modelStatusOnNode(localModelNode, cache)
	return status == v1alpha1.ModelDownloaded || status == v1alpha1.ModelDownloading || modelsInUse(localModelNode).Has(cache.storageKey())
}

// recordEvictions tells the caches of each model that left the node to make room.
func (c *NodeModelsReconciler) recordEvictions(node *corev1.Node, placement placement, caches []LocalModelParams) {
	for _, group := range placement.groups {
		policy := group.group.Spec.GetEvictionPolicy()
		limit := group.group.Spec.StorageLimit.DeepCopy()
		for _, eviction := range group.plan.Evicted {
			c.Log.Info("Evicting model", "node", node.Name, "nodeGroup", group.group.Name, "storageKey", eviction.StorageKey, "for", eviction.For)
			note := fmt.Sprintf("Removed from node %s to bring it within the storageLimit %s of LocalModelNodeGroup %s (policy %s)",
				node.Name, limit.String(), group.group.Name, policy)
			if eviction.For != "" {
				note = fmt.Sprintf("Removed from node %s to make room for %s (LocalModelNodeGroup %s, policy %s)",
					node.Name, localmodelcache.Describe(group.models, []string{eviction.For}), group.group.Name, policy)
			}
			c.record(node, cachesOf(eviction.StorageKey, group.models, caches), corev1.EventTypeNormal, "Evicted", "Evict", note)
		}
	}
}

// recordWaiting tells the caches of each model that the node needs and has no room for. The
// recorder counts an event that repeats, rather than writing it again.
func (c *NodeModelsReconciler) recordWaiting(node *corev1.Node, placement placement, caches []LocalModelParams) {
	for _, group := range placement.groups {
		if len(group.plan.Waiting) == 0 {
			continue
		}
		limit := group.group.Spec.StorageLimit.DeepCopy()
		note := fmt.Sprintf("No room on node %s within the storageLimit %s of LocalModelNodeGroup %s", node.Name, limit.String(), group.group.Name)
		switch on := localmodelcache.Describe(group.models, group.plan.Blocking); {
		case !group.group.Spec.Evicts():
			note += ", whose eviction policy is None. On the node: " + on
		case placement.withoutDisk:
			note += ": the disk of its models is not mounted, so nothing is evicted. On it: " + on
		case !placement.observed:
			note += ": its node agent does not report which models all Pods use, so nothing is evicted. On the node: " + on
		case on == "":
			note += ", even after evicting every model that no Pod there uses"
		default:
			note += ". In use or pinned there: " + on
		}
		// A Pod that waits for room for one of its models holds the others it needs.
		var unstarted []string
		for _, key := range group.plan.Blocking {
			if use := placement.usage[key]; use.InUse() && use.PendingPods == use.Pods {
				unstarted = append(unstarted, key)
			}
		}
		if len(unstarted) > 0 {
			note += ". Only Pods that have not started use " + localmodelcache.Describe(group.models, unstarted) +
				": a Pod that needs models that do not fit together on one node never starts"
		}
		for _, key := range group.plan.Waiting {
			c.record(node, cachesOf(key, group.models, caches), corev1.EventTypeWarning, "WaitingForSpace", "Download", note)
		}
	}
}

func (c *NodeModelsReconciler) record(node *corev1.Node, caches []client.Object, eventType, reason, action, note string) {
	if c.Recorder == nil {
		return
	}
	note = utils.EventNote(note)
	for _, cache := range caches {
		c.Recorder.Eventf(cache, node, eventType, reason, utils.EventAction(action, note), "%s", note)
	}
}

// cachesOf returns the caches of a model.
func cachesOf(storageKey string, models []localmodelcache.GroupModel, caches []LocalModelParams) []client.Object {
	i := slices.IndexFunc(models, func(model localmodelcache.GroupModel) bool { return model.StorageKey == storageKey })
	if i < 0 {
		return nil
	}
	var objects []client.Object
	for j := range caches {
		if caches[j].Object != nil && slices.Contains(models[i].Caches, caches[j].key()) {
			objects = append(objects, caches[j].Object)
		}
	}
	return objects
}

// groupsOfNode returns the node groups the node is in, ordered by name. A node group with an
// invalid node affinity matches no node, so that it cannot hold up the others.
func groupsOfNode(log logr.Logger, nodeGroups []v1alpha1.LocalModelNodeGroup, node *corev1.Node) []*v1alpha1.LocalModelNodeGroup {
	names := matchingNodeGroups(log, nodeGroups, node)
	var groups []*v1alpha1.LocalModelNodeGroup
	for i := range nodeGroups {
		if names.Has(nodeGroups[i].Name) {
			groups = append(groups, &nodeGroups[i])
		}
	}
	slices.SortFunc(groups, func(a, b *v1alpha1.LocalModelNodeGroup) int { return cmp.Compare(a.Name, b.Name) })
	return groups
}

// matchingNodeGroups returns the names of the node groups the node is in. A node group with an
// invalid node affinity matches no node, so that it cannot hold up the others.
func matchingNodeGroups(log logr.Logger, nodeGroups []v1alpha1.LocalModelNodeGroup, node *corev1.Node) sets.Set[string] {
	names := sets.New[string]()
	for i := range nodeGroups {
		matches, err := controllerutils.CheckNodeAffinity(&nodeGroups[i].Spec.PersistentVolumeSpec, *node)
		if err != nil {
			log.Error(err, "Invalid node affinity", "nodeGroup", nodeGroups[i].Name)
			continue
		}
		if matches {
			names.Insert(nodeGroups[i].Name)
		}
	}
	return names
}

// listNodeLocalCaches returns every cache that places a model on nodes and is not being deleted,
// ordered by namespace and name.
func listNodeLocalCaches(ctx context.Context, reader client.Reader) ([]LocalModelParams, error) {
	var caches []LocalModelParams
	clusterCaches := &v1alpha1.LocalModelCacheList{}
	if err := reader.List(ctx, clusterCaches); err != nil {
		return nil, err
	}
	for i := range clusterCaches.Items {
		if clusterCaches.Items[i].DeletionTimestamp.IsZero() {
			caches = append(caches, ExtractLocalModelParams(&clusterCaches.Items[i], nil))
		}
	}
	namespaceCaches := &v1alpha1.LocalModelNamespaceCacheList{}
	if err := reader.List(ctx, namespaceCaches); err != nil {
		return nil, err
	}
	for i := range namespaceCaches.Items {
		cache := &namespaceCaches.Items[i]
		if cache.DeletionTimestamp.IsZero() && !cache.Spec.SharedPVCMode() {
			caches = append(caches, ExtractLocalModelParams(nil, cache))
		}
	}
	slices.SortFunc(caches, func(a, b LocalModelParams) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return caches, nil
}

// allNodes maps any change to a cache or node group to every node.
func (c *NodeModelsReconciler) allNodes(ctx context.Context, _ client.Object) []reconcile.Request {
	names := sets.New[string]()
	nodes := &corev1.NodeList{}
	if err := c.List(ctx, nodes); err != nil {
		c.Log.Error(err, "Unable to list Nodes")
		return nil
	}
	for i := range nodes.Items {
		names.Insert(nodes.Items[i].Name)
	}
	localModelNodes := &v1alpha1.LocalModelNodeList{}
	if err := c.List(ctx, localModelNodes); err != nil {
		c.Log.Error(err, "Unable to list LocalModelNodes")
		return nil
	}
	for i := range localModelNodes.Items {
		names.Insert(localModelNodes.Items[i].Name)
	}
	requests := make([]reconcile.Request, 0, names.Len())
	for name := range names {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return requests
}

func (c *NodeModelsReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if c.APIReader == nil {
		c.APIReader = mgr.GetAPIReader()
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.LocalModelNode{}, builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, ModelUsageChangedPredicate()))).
		Watches(&corev1.Node{}, &handler.EnqueueRequestForObject{}, builder.WithPredicates(NodeChangedPredicate())).
		Watches(&v1alpha1.LocalModelNodeGroup{}, handler.EnqueueRequestsFromMapFunc(c.allNodes), NodeGroupChanged()).
		Watches(&v1alpha1.LocalModelCache{}, handler.EnqueueRequestsFromMapFunc(c.allNodes), CacheChanged()).
		Watches(&v1alpha1.LocalModelNamespaceCache{}, handler.EnqueueRequestsFromMapFunc(c.allNodes), CacheChanged()).
		Complete(c)
}
