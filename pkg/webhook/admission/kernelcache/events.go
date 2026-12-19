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

package kernelcache

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

const (
	// reasonKernelCacheSkipped is the reason of the events that repeat the webhook's warnings.
	reasonKernelCacheSkipped = "KernelCacheSkipped"
	actionAdmitPod           = "AdmitPod"
)

// recordWarnings records each warning that the webhook gives a Pod of a LeaderWorkerSet as a
// Warning event on the LeaderWorkerSet. The API server returns warnings to whoever creates the Pod,
// and LWS's StatefulSets do: without the event, no user sees why a Pod of a group starts without
// the kernel cache. A Pod has no UID yet when it is admitted, so the event is on its workload, with the Pod as the related object. The
// Pods of a Deployment keep their warnings only, and a dry run records nothing.
func (m *PodMutator) recordWarnings(req admission.Request, admitted admittedPod, warnings []string) {
	resolved := admitted.workload
	if m.Recorder == nil || resolved == nil || resolved.Kind != workload.KindLeaderWorkerSet || len(warnings) == 0 || ptr.Deref(req.DryRun, false) {
		return
	}
	leaderWorkerSet := &unstructured.Unstructured{}
	leaderWorkerSet.SetGroupVersionKind(workload.LeaderWorkerSetGVK)
	leaderWorkerSet.SetNamespace(req.Namespace)
	leaderWorkerSet.SetName(resolved.Name)
	leaderWorkerSet.SetUID(resolved.UID)
	// The recorder counts events with the same object, related object, reason and action as one
	// series that keeps the first note, so each Pod is the related object of its own events.
	pod := &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: admitted.name},
	}
	for _, warning := range warnings {
		m.Recorder.Eventf(leaderWorkerSet, pod, corev1.EventTypeWarning, reasonKernelCacheSkipped, actionAdmitPod, "Pod %s: %s", admitted.name, warning)
	}
}
