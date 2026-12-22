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
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierr "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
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
	"github.com/talt5/localmodelcache/pkg/utils"
)

// nodeAgentDisabledKey is the label that the node agent's DaemonSet selects to run on no node.
const nodeAgentDisabledKey = "local.cache.ai/node-agent"

// invalidEntriesInterval is how often the events about invalid entries are recorded again. The API
// server deletes an event after an hour by default.
const invalidEntriesInterval = 30 * time.Minute

// NodeAgentReconciler runs the node agent on the nodes of the LocalModelNodeGroups, as
// KernelCacheNodeReconciler does with its agent and the KernelCacheNodeGroups. It writes the node
// selector, node affinity and tolerations of the agent's DaemonSet, which the chart leaves out.
//
// The agent also stays on a node that left its groups while it has work there: only the agent
// deletes the models from the node's disk and moves finished downloads into place.
type NodeAgentReconciler struct {
	client.Client
	Recorder events.EventRecorder
	Log      logr.Logger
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
	var terms []corev1.NodeSelectorTerm
	valid := r.checkTolerations(daemonSet, config.Tolerations)
	for i := range nodeGroups.Items {
		group := &nodeGroups.Items[i]
		groupTerms, validTerms := r.groupTerms(group)
		terms = append(terms, groupTerms...)
		valid = r.checkTolerations(group, group.Spec.Tolerations) && validTerms && valid
	}
	terms = controllerutils.UnionTerms(terms)
	left, err := r.nodesLeft(ctx, terms)
	if err != nil {
		return ctrl.Result{}, err
	}
	leftTerms, leftTolerations := placeOnNodes(left)

	original := daemonSet.DeepCopy()
	spec := &daemonSet.Spec.Template.Spec
	// The chart sets a node selector until the controller has set the affinity.
	spec.NodeSelector = nil
	spec.Affinity = controllerutils.AgentAffinity(spec.Affinity, slices.Concat(terms, leftTerms), nodeAgentDisabledKey)
	spec.Tolerations = controllerutils.UnionTolerations(localmodelcache.NodeAgentTolerations(config, nodeGroups.Items), leftTolerations)
	if !equality.Semantic.DeepEqual(original.Spec, daemonSet.Spec) {
		r.Log.Info("Updating the nodes of the node agent", "nodeGroups", len(nodeGroups.Items), "nodesThatLeft", len(left))
		if err := r.Patch(ctx, daemonSet, client.MergeFrom(original)); err != nil {
			return ctrl.Result{}, client.IgnoreNotFound(err)
		}
	}
	if !valid {
		return ctrl.Result{RequeueAfter: invalidEntriesInterval}, nil
	}
	return ctrl.Result{}, nil
}

// groupTerms returns the terms that select the nodes of a group, and whether all its terms are
// valid. One that is not matches no node, as in CheckNodeAffinity, so that it cannot hold up the
// other groups: the API server would refuse the whole DaemonSet.
func (r *NodeAgentReconciler) groupTerms(nodeGroup *v1alpha1.LocalModelNodeGroup) ([]corev1.NodeSelectorTerm, bool) {
	affinity := nodeGroup.Spec.PersistentVolumeSpec.NodeAffinity
	if affinity == nil || affinity.Required == nil {
		return nil, true
	}
	var terms []corev1.NodeSelectorTerm
	var problems []string
	for i, term := range affinity.Required.NodeSelectorTerms {
		if err := validateTerm(term); err != nil {
			problems = append(problems, fmt.Sprintf("nodeSelectorTerms[%d]: %v", i, err))
			continue
		}
		terms = append(terms, term)
	}
	r.warn(nodeGroup, "InvalidNodeAffinity", problems)
	return terms, len(problems) == 0
}

// checkTolerations reports whether all tolerations of an object are valid. NodeAgentTolerations
// leaves out those that are not.
func (r *NodeAgentReconciler) checkTolerations(owner client.Object, tolerations []corev1.Toleration) bool {
	problems := localmodelcache.InvalidTolerations(tolerations)
	r.warn(owner, "InvalidTolerations", problems)
	return len(problems) == 0
}

// warn tells the owner of invalid entries that the controller leaves them out. All of them go into
// one event: the recorder counts another one for the same reason as a repetition, and drops its text.
func (r *NodeAgentReconciler) warn(owner client.Object, reason string, problems []string) {
	if len(problems) == 0 {
		return
	}
	note := "The node agent is placed without what is not valid: " + strings.Join(problems, "; ")
	r.Log.Info(note, "reason", reason, "name", owner.GetName())
	if r.Recorder != nil {
		r.Recorder.Eventf(owner, nil, corev1.EventTypeWarning, reason, "PlaceNodeAgent", "%s", utils.EventNote(note))
	}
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
		for _, name := range field.Values {
			if problems := validation.NameIsDNSSubdomain(name, false); len(problems) > 0 {
				return fmt.Errorf("invalid node name %q: %s", name, problems[0])
			}
		}
	}
	_, err := nodeaffinity.NewNodeSelector(&corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{term}})
	return err
}

// nodesLeft returns the nodes that the terms of the groups do not select, where the node agent still
// has work.
func (r *NodeAgentReconciler) nodesLeft(ctx context.Context, groupTerms []corev1.NodeSelectorTerm) ([]*corev1.Node, error) {
	selector, err := nodeaffinity.NewNodeSelector(&corev1.NodeSelector{NodeSelectorTerms: groupTerms})
	if err != nil {
		return nil, err
	}
	localModelNodes := &v1alpha1.LocalModelNodeList{}
	if err := r.List(ctx, localModelNodes); err != nil {
		return nil, err
	}
	var left []*corev1.Node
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
		if !selector.Match(node) {
			left = append(left, node)
		}
	}
	return left, nil
}

// placeOnNodes returns the terms that select single nodes, one for each since the API accepts one
// name in a field selector, and tolerations for the taints that would keep the node agent off them.
// A node that left its group often has the taint of its next owner, which no group tolerates.
func placeOnNodes(nodes []*corev1.Node) ([]corev1.NodeSelectorTerm, []corev1.Toleration) {
	terms := make([]corev1.NodeSelectorTerm, 0, len(nodes))
	var tolerations []corev1.Toleration
	for _, node := range nodes {
		terms = append(terms, corev1.NodeSelectorTerm{MatchFields: []corev1.NodeSelectorRequirement{{
			Key: metav1.ObjectNameField, Operator: corev1.NodeSelectorOpIn, Values: []string{node.Name},
		}}})
		for _, taint := range node.Spec.Taints {
			// Kubernetes sets these by the state of the node, such as while it is cordoned. The Pods of
			// a DaemonSet tolerate those that matter, and each change here restarts every agent.
			passing := strings.HasPrefix(taint.Key, "node.kubernetes.io/") || strings.HasPrefix(taint.Key, "node.cloudprovider.kubernetes.io/")
			if passing || taint.Effect == corev1.TaintEffectPreferNoSchedule {
				continue
			}
			tolerations = append(tolerations, corev1.Toleration{Key: taint.Key, Operator: corev1.TolerationOpEqual, Value: taint.Value, Effect: taint.Effect})
		}
	}
	return controllerutils.UnionTerms(terms), tolerations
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
	taintsChanged := predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return !equality.Semantic.DeepEqual(e.ObjectOld.(*corev1.Node).Spec.Taints, e.ObjectNew.(*corev1.Node).Spec.Taints)
	}}
	return ctrl.NewControllerManagedBy(mgr).
		Named("nodeagent").
		// A Helm rollback, or an upgrade after one that failed, can reset what this controller writes.
		For(&appsv1.DaemonSet{}, builder.WithPredicates(named(key), predicate.GenerationChangedPredicate{})).
		Watches(&v1alpha1.LocalModelNodeGroup{}, nodeAgent, NodeGroupChanged()).
		Watches(&v1alpha1.LocalModelNode{}, nodeAgent, builder.WithPredicates(workChanged)).
		Watches(&corev1.Node{}, nodeAgent, builder.WithPredicates(predicate.Or[client.Object](NodeChangedPredicate(), taintsChanged))).
		Watches(&corev1.ConfigMap{}, nodeAgent, builder.WithPredicates(
			named(types.NamespacedName{Namespace: constants.SystemNamespace, Name: constants.LocalModelConfigMapName}))).
		Complete(r)
}
