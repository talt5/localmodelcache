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

package localmodelcache

import (
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	controllerutils "github.com/talt5/localmodelcache/pkg/controller/v1alpha1/utils"
)

// NodeAgentTolerations returns the tolerations of the node agent and of the download Jobs, which run
// on the same nodes: those of the settings and of every LocalModelNodeGroup. It leaves out the
// InvalidTolerations, so that one group cannot hold up the others: the API server would refuse the
// whole DaemonSet, and every Job.
func NodeAgentTolerations(config *LocalModelConfig, nodeGroups []v1alpha1.LocalModelNodeGroup) []corev1.Toleration {
	all := slices.Clone(config.Tolerations)
	for i := range nodeGroups {
		all = append(all, nodeGroups[i].Spec.Tolerations...)
	}
	return controllerutils.UnionTolerations(ValidTolerations(all))
}

// ValidTolerations returns the tolerations without the InvalidTolerations.
func ValidTolerations(tolerations []corev1.Toleration) []corev1.Toleration {
	return slices.DeleteFunc(slices.Clone(tolerations), func(toleration corev1.Toleration) bool {
		return validateToleration(&toleration) != nil
	})
}

// InvalidTolerations says what is wrong with each toleration that the API server would refuse.
func InvalidTolerations(tolerations []corev1.Toleration) []string {
	var problems []string
	for i := range tolerations {
		if err := validateToleration(&tolerations[i]); err != nil {
			problems = append(problems, fmt.Sprintf("tolerations[%d]: %v", i, err))
		}
	}
	return problems
}

// validateToleration checks a toleration as the API server does in a Pod template. The CRD does not.
func validateToleration(toleration *corev1.Toleration) error {
	if toleration.Key == "" {
		if toleration.Operator != corev1.TolerationOpExists {
			return errors.New("the operator must be Exists when the key is empty")
		}
	} else if problems := validation.IsQualifiedName(toleration.Key); len(problems) > 0 {
		return fmt.Errorf("invalid key %q: %s", toleration.Key, problems[0])
	}
	switch toleration.Operator {
	case corev1.TolerationOpExists:
		if toleration.Value != "" {
			return errors.New("the value must be empty when the operator is Exists")
		}
	case corev1.TolerationOpEqual, "":
		if problems := validation.IsValidLabelValue(toleration.Value); len(problems) > 0 {
			return fmt.Errorf("invalid value %q: %s", toleration.Value, problems[0])
		}
	default:
		// Also Lt and Gt, which the API server refuses unless the cluster turns on the feature gate
		// TaintTolerationComparisonOperators.
		return fmt.Errorf("unsupported operator %q: use Exists or Equal", toleration.Operator)
	}
	switch toleration.Effect {
	case corev1.TaintEffectNoSchedule, corev1.TaintEffectPreferNoSchedule, corev1.TaintEffectNoExecute, "":
	default:
		return fmt.Errorf("unknown effect %q", toleration.Effect)
	}
	if toleration.TolerationSeconds != nil && toleration.Effect != corev1.TaintEffectNoExecute {
		return errors.New("the effect must be NoExecute when tolerationSeconds is set")
	}
	return nil
}
