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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcachelabels "github.com/talt5/localmodelcache/pkg/kernelcache/labels"
)

// RecordDeployment writes the name of the Deployment that owns a Pod to the workload label. The
// name can be longer than a label's value. The label then holds its hash, and an annotation the name.
func RecordDeployment(pod *corev1.Pod, name string) {
	label := kernelcachelabels.Value(name)
	metav1.SetMetaDataLabel(&pod.ObjectMeta, constants.KernelCacheWorkloadLabelKey, label)
	if label != name {
		metav1.SetMetaDataAnnotation(&pod.ObjectMeta, constants.KernelCacheWorkloadAnnotationKey, name)
	}
}

// RecordedDeployment returns the name that RecordDeployment wrote to a Pod, or "" for other Pods.
func RecordedDeployment(pod *corev1.Pod) string {
	label := pod.Labels[constants.KernelCacheWorkloadLabelKey]
	if name := pod.Annotations[constants.KernelCacheWorkloadAnnotationKey]; label != "" && kernelcachelabels.Value(name) == label {
		return name
	}
	return label
}
