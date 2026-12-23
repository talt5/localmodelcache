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
	"maps"
	"slices"
	"sort"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	controllerutils "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/utils"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/nodegroup"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

const (
	kernelCacheNodeAgentDaemonSetName   = "localmodelcache-kernelcache-agent"
	kernelCacheNodeAgentDisabledKey     = "local.cache.ai/kernelcache-agent"
	kernelCacheNodeAgentDisabledValue   = controllerutils.AgentDisabledValue
	kernelCacheNodeReconcileRequestName = "kernelcache-node-reconcile"
)

// KernelCacheNodeReconciler creates KernelCacheNode resources for nodes selected by KernelCacheNodeGroup.
type KernelCacheNodeReconciler struct {
	client.Client
	Reader   client.Reader
	Recorder events.EventRecorder
	Log      logr.Logger
}

func (r *KernelCacheNodeReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	config, err := kernelcacheconfig.Load(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("load KernelCache configuration: %w", err)
	}
	if !config.Enabled {
		// Take the agent off the nodes. Installs that never use the kernel cache may not have it.
		if err := r.reconcileAgentDaemonSet(ctx, nil); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, r.reconcileKernelCacheNodes(ctx, nil)
	}

	groups, valid, err := r.listNodeGroups(ctx)
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileAgentDaemonSet(ctx, groups); err != nil {
		return ctrl.Result{}, err
	}

	if err := r.reconcileKernelCacheNodes(ctx, groups); err != nil {
		return ctrl.Result{}, err
	}

	if !valid {
		return ctrl.Result{RequeueAfter: controllerutils.InvalidEntriesInterval}, nil
	}
	return ctrl.Result{}, nil
}

// listNodeGroups returns the groups that can place the agent, without their invalid tolerations, and
// whether that is everything. The API server would refuse the whole DaemonSet for one entry, so that
// one group would hold up the others. The owner of the group gets an event instead.
func (r *KernelCacheNodeReconciler) listNodeGroups(ctx context.Context) ([]v1alpha1.KernelCacheNodeGroup, bool, error) {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}

	groups := &v1alpha1.KernelCacheNodeGroupList{}
	if err := reader.List(ctx, groups); err != nil {
		return nil, false, err
	}
	usable := make([]v1alpha1.KernelCacheNodeGroup, 0, len(groups.Items))
	valid := true
	for i := range groups.Items {
		group := &groups.Items[i]
		selectorProblems := invalidNodeSelector(group.Spec.NodeSelector)
		tolerationProblems := localmodelcache.InvalidTolerations(group.Spec.Tolerations)
		controllerutils.WarnInvalidEntries(r.Recorder, r.Log, group, "kernel cache agent", "InvalidNodeSelector", selectorProblems)
		controllerutils.WarnInvalidEntries(r.Recorder, r.Log, group, "kernel cache agent", "InvalidTolerations", tolerationProblems)
		valid = valid && len(selectorProblems) == 0 && len(tolerationProblems) == 0
		if len(selectorProblems) > 0 {
			continue
		}
		group.Spec.Tolerations = localmodelcache.ValidTolerations(group.Spec.Tolerations)
		usable = append(usable, *group)
	}
	return usable, valid, nil
}

func (r *KernelCacheNodeReconciler) reconcileKernelCacheNodes(ctx context.Context, groups []v1alpha1.KernelCacheNodeGroup) error {
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}

	nodes := &corev1.NodeList{}
	if err := reader.List(ctx, nodes); err != nil {
		return err
	}
	kernelCacheNodes := &v1alpha1.KernelCacheNodeList{}
	if err := reader.List(ctx, kernelCacheNodes); err != nil {
		return err
	}

	activeNodes := make(map[string]struct{})
	for i := range nodes.Items {
		node := &nodes.Items[i]
		if len(nodegroup.MatchingGroups(node, groups)) == 0 {
			continue
		}
		activeNodes[node.Name] = struct{}{}
	}

	existingNodes := make(map[string]struct{}, len(kernelCacheNodes.Items))
	for i := range kernelCacheNodes.Items {
		existingNodes[kernelCacheNodes.Items[i].Name] = struct{}{}
	}
	for nodeName := range activeNodes {
		if _, exists := existingNodes[nodeName]; exists {
			continue
		}
		kernelCacheNode := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}}
		if err := r.Create(ctx, kernelCacheNode); err != nil && !apierrors.IsAlreadyExists(err) {
			return err
		}
	}

	for i := range kernelCacheNodes.Items {
		kernelCacheNode := &kernelCacheNodes.Items[i]
		if _, exists := activeNodes[kernelCacheNode.Name]; exists {
			continue
		}
		if err := r.Delete(ctx, kernelCacheNode); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// invalidNodeSelector says what is wrong with each label of a group's node selector. A node cannot have
// a label that the API server refuses, so a group with one selects no node.
func invalidNodeSelector(selector map[string]string) []string {
	if len(selector) == 0 {
		return []string{"nodeSelector is empty"}
	}
	var problems []string
	for _, key := range slices.Sorted(maps.Keys(selector)) {
		if invalid := validation.IsQualifiedName(key); len(invalid) > 0 {
			problems = append(problems, fmt.Sprintf("nodeSelector: invalid key %q: %s", key, invalid[0]))
		}
		if invalid := validation.IsValidLabelValue(selector[key]); len(invalid) > 0 {
			problems = append(problems, fmt.Sprintf("nodeSelector: invalid value %q of %q: %s", selector[key], key, invalid[0]))
		}
	}
	return problems
}

func (r *KernelCacheNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&v1alpha1.KernelCacheNodeGroup{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.nodeToNodeGroupRequests), builder.WithPredicates(kernelCacheNodePredicate())).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.nodeToNodeGroupRequests), builder.WithPredicates(r.localModelConfigMapPredicate())).
		Watches(&v1alpha1.KernelCacheNode{}, handler.EnqueueRequestsFromMapFunc(r.nodeToNodeGroupRequests), builder.WithPredicates(kernelCacheNodeDeletedPredicate())).
		Complete(r)
}

// kernelCacheNodeDeletedPredicate passes only deletions. The Pods of a node start without the kernel
// cache while its KernelCacheNode is gone, so one that somebody deleted is created again. The agents
// update the status of theirs often, which changes nothing here.
func kernelCacheNodeDeletedPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

func (r *KernelCacheNodeReconciler) localModelConfigMapPredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(isLocalModelConfigMap)
}

func (r *KernelCacheNodeReconciler) nodeToNodeGroupRequests(context.Context, client.Object) []reconcile.Request {
	return []reconcile.Request{{
		NamespacedName: client.ObjectKey{Name: kernelCacheNodeReconcileRequestName},
	}}
}

func (r *KernelCacheNodeReconciler) reconcileAgentDaemonSet(ctx context.Context, groups []v1alpha1.KernelCacheNodeGroup) error {
	daemonSet := &appsv1.DaemonSet{}
	key := client.ObjectKey{Namespace: constants.SystemNamespace, Name: kernelCacheNodeAgentDaemonSetName}
	reader := r.Reader
	if reader == nil {
		reader = r.Client
	}
	if err := reader.Get(ctx, key, daemonSet); err != nil {
		return fmt.Errorf("get KernelCacheNode agent DaemonSet: %w", err)
	}

	original := daemonSet.DeepCopy()
	if len(groups) > 0 {
		// The chart keeps the agent off all nodes with a node selector while it is disabled.
		daemonSet.Spec.Template.Spec.NodeSelector = nil
	}
	daemonSet.Spec.Template.Spec.Affinity = controllerutils.AgentAffinity(daemonSet.Spec.Template.Spec.Affinity, agentTerms(groups), kernelCacheNodeAgentDisabledKey)
	daemonSet.Spec.Template.Spec.Tolerations = agentTolerations(groups)
	if equality.Semantic.DeepEqual(original.Spec, daemonSet.Spec) {
		return nil
	}
	return r.Patch(ctx, daemonSet, client.MergeFrom(original))
}

// agentTerms returns one term per group, which selects its nodes.
func agentTerms(groups []v1alpha1.KernelCacheNodeGroup) []corev1.NodeSelectorTerm {
	orderedGroups := append([]v1alpha1.KernelCacheNodeGroup(nil), groups...)
	sort.Slice(orderedGroups, func(i, j int) bool {
		return orderedGroups[i].Name < orderedGroups[j].Name
	})

	terms := make([]corev1.NodeSelectorTerm, 0, len(orderedGroups))
	for i := range orderedGroups {
		keys := make([]string, 0, len(orderedGroups[i].Spec.NodeSelector))
		for key := range orderedGroups[i].Spec.NodeSelector {
			keys = append(keys, key)
		}
		sort.Strings(keys)

		expressions := make([]corev1.NodeSelectorRequirement, 0, len(keys))
		for _, key := range keys {
			expressions = append(expressions, corev1.NodeSelectorRequirement{
				Key:      key,
				Operator: corev1.NodeSelectorOpIn,
				Values:   []string{orderedGroups[i].Spec.NodeSelector[key]},
			})
		}
		terms = append(terms, corev1.NodeSelectorTerm{MatchExpressions: expressions})
	}
	return terms
}

func agentTolerations(groups []v1alpha1.KernelCacheNodeGroup) []corev1.Toleration {
	lists := make([][]corev1.Toleration, 0, len(groups))
	for i := range groups {
		lists = append(lists, groups[i].Spec.Tolerations)
	}
	return controllerutils.UnionTolerations(lists...)
}
