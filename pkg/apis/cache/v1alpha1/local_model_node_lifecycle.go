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

package v1alpha1

import (
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// LocalModelNodeConditionType is the type of a LocalModelNodeStatus condition.
type LocalModelNodeConditionType string

// ModelDiskMounted is True while a disk of their own is mounted for the models of the node, and False
// while they would go to the node's own disk. It is absent unless the settings require such a disk.
const ModelDiskMounted LocalModelNodeConditionType = "ModelDiskMounted"

// ModelDiskMounted condition reasons. These are part of the API contract and must remain stable.
const (
	// ReasonModelDiskMounted indicates that a disk is mounted for the models.
	ReasonModelDiskMounted = "ModelDiskMounted"
	// ReasonModelDiskNotMounted indicates that the models would go to the node's own disk.
	ReasonModelDiskNotMounted = "ModelDiskNotMounted"
)

// GetCondition returns the condition of the given type, or nil if absent.
func (s *LocalModelNodeStatus) GetCondition(conditionType LocalModelNodeConditionType) *metav1.Condition {
	return meta.FindStatusCondition(s.Conditions, string(conditionType))
}

// ModelDiskMissing reports whether the node agent found that the disk of the models is not mounted.
func (s *LocalModelNodeStatus) ModelDiskMissing() bool {
	return meta.IsStatusConditionFalse(s.Conditions, string(ModelDiskMounted))
}

// MarkModelDiskMounted marks the ModelDiskMounted condition True. The message says which disk it is.
func (s *LocalModelNodeStatus) MarkModelDiskMounted(message string, observedGeneration int64) {
	s.setModelDisk(metav1.ConditionTrue, ReasonModelDiskMounted, message, observedGeneration)
}

// MarkModelDiskNotMounted marks the ModelDiskMounted condition False. The message says where the models
// would go.
func (s *LocalModelNodeStatus) MarkModelDiskNotMounted(message string, observedGeneration int64) {
	s.setModelDisk(metav1.ConditionFalse, ReasonModelDiskNotMounted, message, observedGeneration)
}

// ClearModelDisk removes the ModelDiskMounted condition, for settings that do not require a disk.
func (s *LocalModelNodeStatus) ClearModelDisk() {
	meta.RemoveStatusCondition(&s.Conditions, string(ModelDiskMounted))
}

func (s *LocalModelNodeStatus) setModelDisk(status metav1.ConditionStatus, reason, message string, observedGeneration int64) {
	meta.SetStatusCondition(&s.Conditions, metav1.Condition{
		Type:               string(ModelDiskMounted),
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: observedGeneration,
	})
}
