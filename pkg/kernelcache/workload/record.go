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

package workload

import (
	"encoding/json"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcachelabels "github.com/talt5/localmodelcache/pkg/kernelcache/labels"
)

// Record writes the name of the workload that owns a Pod to the workload label. The name can be
// longer than a label's value. The label then holds its hash, and an annotation the name.
func Record(pod *corev1.Pod, name string) {
	label := kernelcachelabels.Value(name)
	metav1.SetMetaDataLabel(&pod.ObjectMeta, constants.KernelCacheWorkloadLabelKey, label)
	if label != name {
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, constants.KernelCacheWorkloadAnnotationKey, name)
	}
}

// RecordedName returns the name that Record wrote to a Pod, or "" for other Pods.
func RecordedName(pod *corev1.Pod) string {
	label := pod.Labels[constants.KernelCacheWorkloadLabelKey]
	if name := pod.Annotations[constants.KernelCacheWorkloadAnnotationKey]; label != "" && kernelcachelabels.Value(name) == label {
		return name
	}
	return label
}

// RecordedCaptureID names the captures of a Pod that Record and RecordGroup wrote to, as
// Workload.CaptureID does for the workload that owns it: its revision and, in a multi-node group, its
// place there. It is empty for a Pod without a revision.
func RecordedCaptureID(pod *corev1.Pod) string {
	group, err := RecordedGroup(pod)
	if err != nil {
		return ""
	}
	if group == nil {
		return pod.Labels[appsv1.DefaultDeploymentUniqueLabelKey]
	}
	return constants.KernelCacheGroupRevisionID(pod.Labels[LeaderWorkerSetRevisionLabel], group.WorkerIndex)
}

// GroupRecord is what the kernel cache webhook records on a Pod of a multi-node group: its place
// in the group, and the runtime hash of the group's leader. Both are factors of its caches, and the
// workers of a group read the leader's runtime hash from their leader.
type GroupRecord struct {
	Size              int32  `json:"size"`
	WorkerIndex       int32  `json:"workerIndex"`
	LeaderRuntimeHash string `json:"leaderRuntimeHash"`
}

// RecordGroup writes the Pod's group to its annotation, and removes the annotation from a Pod
// without a group, whose template may carry one.
func RecordGroup(pod *corev1.Pod, group *GroupRecord) error {
	if group == nil {
		delete(pod.Annotations, constants.KernelCacheGroupAnnotationKey)
		return nil
	}
	value, err := json.Marshal(group)
	if err != nil {
		return err
	}
	metav1.SetMetaDataAnnotation(&pod.ObjectMeta, constants.KernelCacheGroupAnnotationKey, string(value))
	return nil
}

// RecordedGroup returns the group that RecordGroup wrote to a Pod, nil for a Pod without one.
func RecordedGroup(pod *corev1.Pod) (*GroupRecord, error) {
	value, found := pod.Annotations[constants.KernelCacheGroupAnnotationKey]
	if !found {
		return nil, nil
	}
	group := &GroupRecord{}
	if err := json.Unmarshal([]byte(value), group); err != nil {
		return nil, fmt.Errorf("the Pod's %s annotation is invalid: %w", constants.KernelCacheGroupAnnotationKey, err)
	}
	if group.Size < 1 || group.WorkerIndex < 0 || group.WorkerIndex >= group.Size {
		return nil, fmt.Errorf("the Pod's %s annotation names worker %d of a group of %d", constants.KernelCacheGroupAnnotationKey, group.WorkerIndex, group.Size)
	}
	return group, nil
}
