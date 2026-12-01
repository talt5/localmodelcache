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
	"slices"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	controllerutils "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/utils"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

// NodeGroupReconciler writes the status of each LocalModelNodeGroup: the space its models take on
// each of its nodes, from the LocalModelNodes. Nothing else writes it.
type NodeGroupReconciler struct {
	client.Client
	Log logr.Logger
}

func (r *NodeGroupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeGroup := &v1alpha1.LocalModelNodeGroup{}
	if err := r.Get(ctx, req.NamespacedName, nodeGroup); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	nodes := &corev1.NodeList{}
	if err := r.List(ctx, nodes); err != nil {
		return ctrl.Result{}, err
	}
	localModelNodes := &v1alpha1.LocalModelNodeList{}
	if err := r.List(ctx, localModelNodes); err != nil {
		return ctrl.Result{}, err
	}
	caches, err := listNodeLocalCaches(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	usages := make([]localmodelcache.CacheUsage, 0, len(caches))
	for i := range caches {
		usages = append(usages, caches[i].Usage)
	}

	status := groupStatus(nodeGroup, nodes.Items, localModelNodes.Items, localmodelcache.GroupModels(usages, nodeGroup.Name))
	if equality.Semantic.DeepEqual(&nodeGroup.Status, status) {
		return ctrl.Result{}, nil
	}
	patch := client.MergeFromWithOptions(nodeGroup.DeepCopy(), client.MergeFromWithOptimisticLock{})
	nodeGroup.Status = *status
	return ctrl.Result{}, r.Status().Patch(ctx, nodeGroup, patch)
}

// groupStatus sums, for each node of the group, the sizes of the group's models that its
// LocalModelNode lists, each folder once. A model whose caches are gone is leaving the node and
// counts as zero.
func groupStatus(nodeGroup *v1alpha1.LocalModelNodeGroup, nodes []corev1.Node, localModelNodes []v1alpha1.LocalModelNode, models []localmodelcache.GroupModel) *v1alpha1.LocalModelNodeGroupStatus {
	sizes := make(map[string]resource.Quantity, len(models))
	for i := range models {
		sizes[models[i].StorageKey] = models[i].Size
	}
	byName := make(map[string]*v1alpha1.LocalModelNode, len(localModelNodes))
	for i := range localModelNodes {
		byName[localModelNodes[i].Name] = &localModelNodes[i]
	}

	status := &v1alpha1.LocalModelNodeGroupStatus{Used: resource.Quantity{Format: resource.BinarySI}}
	for i := range nodes {
		if matches, err := controllerutils.CheckNodeAffinity(&nodeGroup.Spec.PersistentVolumeSpec, nodes[i]); err != nil || !matches {
			continue
		}
		keys := sets.New[string]()
		if localModelNode := byName[nodes[i].Name]; localModelNode != nil {
			for j := range localModelNode.Spec.LocalModels {
				if model := &localModelNode.Spec.LocalModels[j]; model.NodeGroup == nodeGroup.Name {
					keys.Insert(model.StorageKey())
				}
			}
		}
		used := resource.Quantity{Format: resource.BinarySI}
		for key := range keys {
			// Caches created before ValidateModelSize may have a negative size.
			if size := sizes[key]; size.Sign() > 0 {
				used.Add(size)
			}
		}
		status.Nodes = append(status.Nodes, v1alpha1.NodeGroupNode{Name: nodes[i].Name, Used: used})
		if used.Cmp(status.Used) > 0 {
			status.Used = used.DeepCopy()
		}
	}
	slices.SortFunc(status.Nodes, func(a, b v1alpha1.NodeGroupNode) int { return cmp.Compare(a.Name, b.Name) })
	status.Available = available(nodeGroup.Spec.StorageLimit, status.Used)
	return status
}

// available is what is left of the limit, or zero.
func available(limit, used resource.Quantity) resource.Quantity {
	left := limit.DeepCopy()
	left.Sub(used)
	if left.Sign() < 0 {
		return resource.Quantity{Format: resource.BinarySI}
	}
	return left
}

// nodeGroupsOf reconciles the node groups a cache names. An update maps both its old and new
// groups.
func nodeGroupsOf(_ context.Context, obj client.Object) []reconcile.Request {
	var groups []string
	switch cache := obj.(type) {
	case *v1alpha1.LocalModelCache:
		groups = cache.Spec.NodeGroups
	case *v1alpha1.LocalModelNamespaceCache:
		groups = cache.Spec.NodeGroups
	}
	return groupRequests(groups)
}

// nodeGroupsListed reconciles the node groups whose models a LocalModelNode lists. An update maps
// both its old and new list.
func nodeGroupsListed(_ context.Context, obj client.Object) []reconcile.Request {
	localModelNode := obj.(*v1alpha1.LocalModelNode)
	groups := make([]string, 0, len(localModelNode.Spec.LocalModels))
	for i := range localModelNode.Spec.LocalModels {
		groups = append(groups, localModelNode.Spec.LocalModels[i].NodeGroup)
	}
	return groupRequests(groups)
}

func groupRequests(groups []string) []reconcile.Request {
	requests := make([]reconcile.Request, 0, len(groups))
	for _, name := range sets.List(sets.New(groups...)) {
		if name != "" {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
		}
	}
	return requests
}

// allNodeGroups maps a change to a node, which can join or leave any group, to every group.
func (r *NodeGroupReconciler) allNodeGroups(ctx context.Context, _ client.Object) []reconcile.Request {
	nodeGroups := &v1alpha1.LocalModelNodeGroupList{}
	if err := r.List(ctx, nodeGroups); err != nil {
		r.Log.Error(err, "Unable to list LocalModelNodeGroups")
		return nil
	}
	names := make([]string, 0, len(nodeGroups.Items))
	for i := range nodeGroups.Items {
		names = append(names, nodeGroups.Items[i].Name)
	}
	return groupRequests(names)
}

func (r *NodeGroupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	specChanged := builder.WithPredicates(predicate.GenerationChangedPredicate{})
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.LocalModelNodeGroup{}, specChanged).
		Watches(&v1alpha1.LocalModelNode{}, handler.EnqueueRequestsFromMapFunc(nodeGroupsListed), specChanged).
		Watches(&v1alpha1.LocalModelCache{}, handler.EnqueueRequestsFromMapFunc(nodeGroupsOf), specChanged).
		Watches(&v1alpha1.LocalModelNamespaceCache{}, handler.EnqueueRequestsFromMapFunc(nodeGroupsOf), specChanged).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.allNodeGroups), builder.WithPredicates(NodeChangedPredicate())).
		Complete(r)
}
