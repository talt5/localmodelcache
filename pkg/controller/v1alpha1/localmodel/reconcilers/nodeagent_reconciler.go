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
	"errors"
	"fmt"
	"slices"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/component-helpers/scheduling/corev1/nodeaffinity"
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
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

// nodeAgentDisabledKey is the label that the node agent's DaemonSet selects to run on no node.
const nodeAgentDisabledKey = "local.cache.ai/node-agent"

// NodeAgentReconciler runs the node agent on the nodes of the LocalModelNodeGroups, as
// KernelCacheNodeReconciler does with its agent and the KernelCacheNodeGroups. It writes the node
// selector, node affinity and tolerations of the agent's DaemonSet, which the chart leaves out.
//
// The agent also stays on a node that left its groups while it has work there: only the agent
// deletes the models from the node's disk and moves finished downloads into place.
type NodeAgentReconciler struct {
	client.Client
	Log logr.Logger
}

func (r *NodeAgentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	daemonSet := &appsv1.DaemonSet{}
	if err := r.Get(ctx, req.NamespacedName, daemonSet); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	config, err := localmodelcache.ReadLocalModelConfig(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	nodeGroups := &v1alpha1.LocalModelNodeGroupList{}
	if err := r.List(ctx, nodeGroups); err != nil {
		return ctrl.Result{}, err
	}
	terms := r.groupTerms(nodeGroups.Items)
	left, err := r.nodesLeft(ctx, terms)
	if err != nil {
		return ctrl.Result{}, err
	}
	tolerations, invalid := localmodelcache.NodeAgentTolerations(config, nodeGroups.Items)
	if invalid != nil {
		r.Log.Error(invalid, "Leaving out invalid tolerations")
	}

	original := daemonSet.DeepCopy()
	spec := &daemonSet.Spec.Template.Spec
	if len(left) > 0 {
		// The group whose tolerations let the agent run on such a node may be gone.
		tolerations = controllerutils.UnionTolerations(tolerations, spec.Tolerations)
	}
	// The chart sets a node selector until the controller has set the affinity.
	spec.NodeSelector = nil
	spec.Affinity = controllerutils.AgentAffinity(spec.Affinity, slices.Concat(terms, left), nodeAgentDisabledKey)
	spec.Tolerations = tolerations
	if equality.Semantic.DeepEqual(original.Spec, daemonSet.Spec) {
		return ctrl.Result{}, nil
	}
	r.Log.Info("Updating the nodes of the node agent", "nodeGroups", len(nodeGroups.Items), "nodesThatLeft", len(left))
	return ctrl.Result{}, client.IgnoreNotFound(r.Patch(ctx, daemonSet, client.MergeFrom(original)))
}

// groupTerms returns the terms that select the nodes of the groups. A term that is not valid
// matches no node, as in CheckNodeAffinity, so that it cannot hold up the other groups: the API
// server would refuse the whole DaemonSet.
func (r *NodeAgentReconciler) groupTerms(nodeGroups []v1alpha1.LocalModelNodeGroup) []corev1.NodeSelectorTerm {
	var terms []corev1.NodeSelectorTerm
	for i := range nodeGroups {
		affinity := nodeGroups[i].Spec.PersistentVolumeSpec.NodeAffinity
		if affinity == nil || affinity.Required == nil {
			continue
		}
		for _, term := range affinity.Required.NodeSelectorTerms {
			if err := validateTerm(term); err != nil {
				r.Log.Error(err, "Invalid node affinity", "nodeGroup", nodeGroups[i].Name)
				continue
			}
			terms = append(terms, term)
		}
	}
	return controllerutils.UnionTerms(terms)
}

// validateTerm checks a node selector term as the API server does. The CRD does not.
func validateTerm(term corev1.NodeSelectorTerm) error {
	if len(term.MatchExpressions) == 0 && len(term.MatchFields) == 0 {
		return errors.New("an empty node selector term matches no node")
	}
	for _, field := range term.MatchFields {
		if field.Key != metav1.ObjectNameField {
			return fmt.Errorf("matchFields key %q is not %s", field.Key, metav1.ObjectNameField)
		}
	}
	_, err := nodeaffinity.NewNodeSelector(&corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{term}})
	return err
}

// nodesLeft returns a term for each node that the terms of the groups do not select, where the node
// agent still has work. A term selects a single name: the API accepts no more in a field selector.
func (r *NodeAgentReconciler) nodesLeft(ctx context.Context, groupTerms []corev1.NodeSelectorTerm) ([]corev1.NodeSelectorTerm, error) {
	selector, err := nodeaffinity.NewNodeSelector(&corev1.NodeSelector{NodeSelectorTerms: groupTerms})
	if err != nil {
		return nil, err
	}
	localModelNodes := &v1alpha1.LocalModelNodeList{}
	if err := r.List(ctx, localModelNodes); err != nil {
		return nil, err
	}
	var left []corev1.NodeSelectorTerm
	for i := range localModelNodes.Items {
		localModelNode := &localModelNodes.Items[i]
		if !agentHasWork(localModelNode) {
			continue
		}
		node := &corev1.Node{}
		if err := r.Get(ctx, types.NamespacedName{Name: localModelNode.Name}, node); apierr.IsNotFound(err) {
			continue
		} else if err != nil {
			return nil, err
		}
		if selector.Match(node) {
			continue
		}
		left = append(left, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name},
		}}})
	}
	return controllerutils.UnionTerms(left), nil
}

// agentHasWork reports whether the node agent last reported models on its node, or Pods that use
// them. It goes by the status and not the spec, which can list a model for a node where no agent ever
// ran. The agent drops the status of a model only once the model's folder is gone.
func agentHasWork(localModelNode *v1alpha1.LocalModelNode) bool {
	return len(localModelNode.Status.ModelStatus) > 0 || len(localModelNode.Status.FoundModels) > 0 || modelsInUse(localModelNode).Len() > 0
}

func (r *NodeAgentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	key := types.NamespacedName{Namespace: constants.SystemNamespace, Name: constants.NodeAgentDaemonSetName}
	nodeAgent := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: key}}
	})
	named := func(key types.NamespacedName) predicate.Predicate {
		return predicate.NewPredicateFuncs(func(obj client.Object) bool { return client.ObjectKeyFromObject(obj) == key })
	}
	workChanged := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return agentHasWork(e.ObjectOld.(*v1alpha1.LocalModelNode)) != agentHasWork(e.ObjectNew.(*v1alpha1.LocalModelNode))
	}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("nodeagent").
		// A Helm rollback, or an upgrade after one that failed, can reset what this controller writes.
		For(&appsv1.DaemonSet{}, builder.WithPredicates(named(key), predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.LocalModelNodeGroup{}, nodeAgent, NodeGroupChanged()).
		Watches(&v1alpha1.LocalModelNode{}, nodeAgent, builder.WithPredicates(workChanged)).
		Watches(&corev1.Node{}, nodeAgent, builder.WithPredicates(NodeChangedPredicate())).
		Watches(&corev1.ConfigMap{}, nodeAgent, builder.WithPredicates(
			named(types.NamespacedName{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName}))).
		Complete(r)
}
