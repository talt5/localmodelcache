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
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
	"github.com/talt5/localmodelcache/pkg/utils"
)

const (
	// reasonKernelCacheSkipped is the reason of the events that repeat the webhook's warnings about
	// a kernel cache that a Pod does without.
	reasonKernelCacheSkipped = "KernelCacheSkipped"
	// reasonKernelCacheWarning is the reason of the events that repeat its other warnings.
	reasonKernelCacheWarning = "KernelCacheWarning"
	actionAdmitPod           = "AdmitPod"
)

// recordWarnings records the warnings that the webhook gives a Pod of a Deployment or a
// LeaderWorkerSet as Warning events on the workload. The API server returns warnings to whoever
// creates the Pod, and ReplicaSets and LWS's StatefulSets do: without the events, no user sees why
// a Pod starts without the kernel cache. A Pod has no UID yet when it is admitted, so the events are
// on its workload. Their related object is the Pod, or for a Pod of a Deployment, which has no name
// yet either, its ReplicaSet. A dry run records nothing.
func (m *PodMutator) recordWarnings(req admission.Request, admitted admittedPod, warnings []string) {
	resolved := admitted.workload
	if m.Recorder == nil || resolved == nil || len(warnings) == 0 || ptr.Deref(req.DryRun, false) {
		return
	}
	var related runtime.Object
	var pod string
	switch resolved.Kind {
	case workload.KindLeaderWorkerSet:
		related = &corev1.Pod{
			TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
			ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: admitted.name},
		}
		pod = "Pod " + admitted.name
	case workload.KindDeployment:
		owner := resolved.CaptureOwner
		related = &appsv1.ReplicaSet{
			TypeMeta:   metav1.TypeMeta{APIVersion: owner.APIVersion, Kind: owner.Kind},
			ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, Name: owner.Name, UID: owner.UID},
		}
		pod = "Pod of ReplicaSet " + owner.Name
	default:
		return
	}
	// Each reason gets one event with all its warnings.
	notes := map[string][]string{}
	for _, warning := range warnings {
		reason := reasonKernelCacheWarning
		if skipsTheCache(warning) {
			reason = reasonKernelCacheSkipped
		}
		notes[reason] = append(notes[reason], warning)
	}
	for _, reason := range []string{reasonKernelCacheSkipped, reasonKernelCacheWarning} {
		if len(notes[reason]) > 0 {
			note := utils.EventNote(pod + ": " + strings.Join(notes[reason], "; "))
			m.Recorder.Eventf(resolved.Object(req.Namespace), related, corev1.EventTypeWarning, reason, utils.EventAction(actionAdmitPod, note), "%s", note)
		}
	}
}

// skipsTheCache reports whether a warning tells that the Pod does without a kernel cache, or without
// capturing one.
func skipsTheCache(warning string) bool {
	for _, prefix := range []string{"kernel cache skipped:", "kernel cache mount skipped:", "kernel cache capture skipped:"} {
		if strings.HasPrefix(warning, prefix) {
			return true
		}
	}
	return false
}
