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
	"context"
	"slices"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/clock"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

// DefaultUsageCheckInterval is how often a node group that evicts models looks for the Pods that
// use them.
const DefaultUsageCheckInterval = time.Minute

// NodeGroupReconciler writes the status of each LocalModelNodeGroup: the space its models use and,
// while its eviction policy is not None, the state of each model. NodeModelsReconciler keeps the
// models that the status marks Evicted or Pending off the group's nodes. Nothing else writes it.
type NodeGroupReconciler struct {
	client.Client
	// APIReader lists the Pods that use the models, which the manager does not cache.
	APIReader client.Reader
	Recorder  events.EventRecorder
	Log       logr.Logger
	// Clock is the real clock unless a test sets another.
	Clock clock.PassiveClock
	// UsageCheckInterval is how often a group that evicts models looks for the Pods that use them,
	// DefaultUsageCheckInterval if zero.
	UsageCheckInterval time.Duration
}

func (r *NodeGroupReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	nodeGroup := &v1alpha1.LocalModelNodeGroup{}
	if err := r.Get(ctx, req.NamespacedName, nodeGroup); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	usages, caches, err := r.listCaches(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	status := nodeGroup.Status.DeepCopy()
	var plan *localmodelcache.Plan
	var models []localmodelcache.GroupModel
	if nodeGroup.Spec.Evicts() {
		models = localmodelcache.GroupModels(usages, nodeGroup.Name)
		if plan, err = r.plan(ctx, nodeGroup, models); err != nil {
			return ctrl.Result{}, err
		}
		status.Models, status.Used = plan.Models, plan.Used
		if len(status.Models) == 0 {
			status.Models = nil
		}
	} else {
		status.Models, status.Used = nil, localmodelcache.GroupTotal(usages, nodeGroup.Name)
	}
	status.Available = available(nodeGroup.Spec.StorageLimit, status.Used)

	if !equality.Semantic.DeepEqual(&nodeGroup.Status, status) {
		patch := client.MergeFromWithOptions(nodeGroup.DeepCopy(), client.MergeFromWithOptimisticLock{})
		nodeGroup.Status = *status
		if err := r.Status().Patch(ctx, nodeGroup, patch); err != nil {
			return ctrl.Result{}, err
		}
		if plan != nil {
			r.recordChanges(nodeGroup, plan, models, caches)
		}
	}
	if plan == nil {
		return ctrl.Result{}, nil
	}
	r.recordWaiting(nodeGroup, plan, models, caches)
	return ctrl.Result{RequeueAfter: r.usageCheckInterval()}, nil
}

// plan decides which models of a group that evicts models are on its nodes, with the Pods that use
// them now and the models that the nodes hold.
func (r *NodeGroupReconciler) plan(ctx context.Context, nodeGroup *v1alpha1.LocalModelNodeGroup, models []localmodelcache.GroupModel) (*localmodelcache.Plan, error) {
	keys := sets.New[string]()
	for i := range models {
		keys.Insert(models[i].StorageKey)
	}
	groups := &v1alpha1.LocalModelNodeGroupList{}
	if err := r.List(ctx, groups); err != nil {
		return nil, err
	}
	inUse, err := localmodelcache.ModelsInUse(ctx, r.Client, r.APIReader, nodeGroup, groups.Items, keys)
	if err != nil {
		return nil, err
	}
	onNodes, err := localmodelcache.ModelsOnNodes(ctx, r.Client, nodeGroup.Name)
	if err != nil {
		return nil, err
	}
	plan := localmodelcache.PlanGroup(nodeGroup.Spec.StorageLimit, nodeGroup.Spec.GetEvictionPolicy(), models,
		nodeGroup.Status.Models, inUse, onNodes, metav1.NewTime(r.clock().Now()))
	for _, eviction := range plan.Evicted {
		r.Log.Info("Evicting model", "nodeGroup", nodeGroup.Name, "storageKey", eviction.StorageKey, "for", eviction.For)
	}
	return &plan, nil
}

// listCaches returns the usage of every cache that places a model on nodes and is not being
// deleted, and the caches by name.
func (r *NodeGroupReconciler) listCaches(ctx context.Context) ([]localmodelcache.CacheUsage, map[types.NamespacedName]client.Object, error) {
	var usages []localmodelcache.CacheUsage
	caches := map[types.NamespacedName]client.Object{}
	clusterCaches := &v1alpha1.LocalModelCacheList{}
	if err := r.List(ctx, clusterCaches); err != nil {
		return nil, nil, err
	}
	for i := range clusterCaches.Items {
		if cache := &clusterCaches.Items[i]; cache.DeletionTimestamp.IsZero() {
			usage := localmodelcache.CacheUsageOf(cache)
			usages, caches[usage.Cache] = append(usages, usage), cache
		}
	}
	namespaceCaches := &v1alpha1.LocalModelNamespaceCacheList{}
	if err := r.List(ctx, namespaceCaches); err != nil {
		return nil, nil, err
	}
	for i := range namespaceCaches.Items {
		if cache := &namespaceCaches.Items[i]; cache.DeletionTimestamp.IsZero() && !cache.Spec.SharedPVCMode() {
			usage := localmodelcache.NamespaceCacheUsageOf(cache)
			usages, caches[usage.Cache] = append(usages, usage), cache
		}
	}
	return usages, caches, nil
}

// recordChanges tells the caches of each model that the plan evicted or brought back.
func (r *NodeGroupReconciler) recordChanges(nodeGroup *v1alpha1.LocalModelNodeGroup, plan *localmodelcache.Plan, models []localmodelcache.GroupModel, caches map[types.NamespacedName]client.Object) {
	policy := nodeGroup.Spec.GetEvictionPolicy()
	for _, eviction := range plan.Evicted {
		note := "LocalModelNodeGroup %s removed the model from its nodes to stay within its storageLimit (policy %s)"
		args := []any{nodeGroup.Name, policy}
		if model := plan.Model(eviction.For); model != nil {
			note = "LocalModelNodeGroup %s removed the model from its nodes to make room for %s (policy %s)"
			args = []any{nodeGroup.Name, model.SourceModelUri, policy}
		}
		r.record(nodeGroup, cachesOf(eviction.StorageKey, models, caches), corev1.EventTypeNormal, "Evicted", "Evict", note, args...)
	}
	for _, key := range plan.Restored {
		r.record(nodeGroup, cachesOf(key, models, caches), corev1.EventTypeNormal, "Restored", "Download",
			"LocalModelNodeGroup %s downloads the model again", nodeGroup.Name)
	}
}

// recordWaiting tells the caches of each model that wants room and did not get it. The recorder
// counts an event that repeats, rather than writing it again.
func (r *NodeGroupReconciler) recordWaiting(nodeGroup *v1alpha1.LocalModelNodeGroup, plan *localmodelcache.Plan, models []localmodelcache.GroupModel, caches map[types.NamespacedName]client.Object) {
	limit := nodeGroup.Spec.StorageLimit.DeepCopy()
	for _, key := range plan.Waiting {
		r.record(nodeGroup, cachesOf(key, models, caches), corev1.EventTypeWarning, "WaitingForSpace", "Admit",
			"No room on LocalModelNodeGroup %s within its storageLimit %s: its other models are in use, pinned, no older than this one, or got the room first",
			nodeGroup.Name, limit.String())
	}
}

func (r *NodeGroupReconciler) record(nodeGroup *v1alpha1.LocalModelNodeGroup, caches []client.Object, eventType, reason, action, note string, args ...any) {
	if r.Recorder == nil {
		return
	}
	for _, cache := range caches {
		r.Recorder.Eventf(cache, nodeGroup, eventType, reason, action, note, args...)
	}
}

// cachesOf returns the caches of a model.
func cachesOf(storageKey string, models []localmodelcache.GroupModel, caches map[types.NamespacedName]client.Object) []client.Object {
	i := slices.IndexFunc(models, func(model localmodelcache.GroupModel) bool { return model.StorageKey == storageKey })
	if i < 0 {
		return nil
	}
	objects := make([]client.Object, 0, len(models[i].Caches))
	for _, name := range models[i].Caches {
		if cache, ok := caches[name]; ok {
			objects = append(objects, cache)
		}
	}
	return objects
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

func (r *NodeGroupReconciler) clock() clock.PassiveClock {
	if r.Clock == nil {
		return clock.RealClock{}
	}
	return r.Clock
}

func (r *NodeGroupReconciler) usageCheckInterval() time.Duration {
	if r.UsageCheckInterval == 0 {
		return DefaultUsageCheckInterval
	}
	return r.UsageCheckInterval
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
	requests := make([]reconcile.Request, 0, len(groups))
	for _, name := range sets.List(sets.New(groups...)) {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Name: name}})
	}
	return requests
}

func (r *NodeGroupReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	// A cache's spec or its pin label.
	cacheChanged := builder.WithPredicates(predicate.Or[client.Object](predicate.GenerationChangedPredicate{}, predicate.LabelChangedPredicate{}))
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.LocalModelNodeGroup{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.LocalModelCache{}, handler.EnqueueRequestsFromMapFunc(nodeGroupsOf), cacheChanged).
		Watches(&v1alpha1.LocalModelNamespaceCache{}, handler.EnqueueRequestsFromMapFunc(nodeGroupsOf), cacheChanged).
		Complete(r)
}
