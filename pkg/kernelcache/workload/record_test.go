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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/talt5/localmodelcache/pkg/constants"
)

// A label holds 63 characters, and the name of a Deployment up to 253.
func TestRecordDeployment(t *testing.T) {
	for name, deployment := range map[string]string{
		"short":          "vllm",
		"with dots":      "llama-3.1-8b.v2",
		"63 characters":  strings.Repeat("a", 63),
		"64 characters":  strings.Repeat("a", 64),
		"253 characters": strings.Repeat("a", 250) + ".bc",
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{}
			RecordDeployment(pod, deployment)
			label := pod.Labels[constants.KernelCacheWorkloadLabelKey]
			require.NotEmpty(t, label)
			require.Empty(t, validation.IsValidLabelValue(label))
			require.Equal(t, deployment, RecordedDeployment(pod))
			if len(deployment) <= validation.LabelValueMaxLength {
				require.Equal(t, deployment, label)
				require.Empty(t, pod.Annotations)
			}
		})
	}
}

func TestRecordedDeploymentBelongsToTheLabel(t *testing.T) {
	require.Empty(t, RecordedDeployment(&corev1.Pod{}))

	// The label decides: a Pod template can hold anything in the annotation.
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
		constants.KernelCacheWorkloadAnnotationKey: "other",
	}}}
	require.Empty(t, RecordedDeployment(pod))
	RecordDeployment(pod, "vllm")
	require.Equal(t, "vllm", RecordedDeployment(pod))

	long := strings.Repeat("a", 64)
	RecordDeployment(pod, long)
	require.Equal(t, long, RecordedDeployment(pod))
}
