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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

func usagePod(name, refs string, status corev1.PodStatus) corev1.Pod {
	status.Phase = corev1.PodRunning
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team", UID: types.UID(name), Annotations: map[string]string{constants.KernelCacheUsageAnnotationKey: refs}},
		Spec:       corev1.PodSpec{NodeName: "node-a"},
		Status:     status,
	}
}

func TestBuildKernelCacheUsageKeepsOnlyPodsThatLoadedTheCache(t *testing.T) {
	loaded := linkerStatus(gpumodel.Decision{GPUModel: "Tesla T4", Identified: true, KernelCache: "team/cache"})
	finished := usagePod("finished", "team/cache", loaded)
	finished.Status.Phase = corev1.PodSucceeded
	earlier := linkerStatus(gpumodel.Decision{})
	earlier.InitContainerStatuses[0].State.Terminated.Message = ""

	usage := buildKernelCacheUsage([]corev1.Pod{
		usagePod("loaded", "team/other,team/cache", loaded),
		// The linker of an earlier release mounts one cache and reports nothing.
		usagePod("earlier-release", "team/cache", earlier),
		finished,
		usagePod("not-started", "team/cache", corev1.PodStatus{}),
		usagePod("loaded-another", "team/cache,team/other", linkerStatus(gpumodel.Decision{Identified: true, KernelCache: "team/other"})),
		usagePod("another-gpu", "team/cache", linkerStatus(gpumodel.Decision{GPUModel: "NVIDIA L4", Identified: true, Message: "no kernel cache for NVIDIA L4"})),
		usagePod("other-cache", "team/other", loaded),
	}, "team/cache", nil)
	require.NotNil(t, usage)
	names := make([]string, 0, len(usage.Pods))
	for _, pod := range usage.Pods {
		names = append(names, pod.PodRef.Name)
	}
	require.ElementsMatch(t, []string{"loaded", "earlier-release"}, names)
	require.EqualValues(t, 2, usage.TotalPodsUsing)
}

// A Pod lists a cache for each GPU model. All of them learn when its linker is done.
func TestPodUsageChangeReachesEveryCacheOfThePod(t *testing.T) {
	pod := usagePod("pod", "team/first,team/second,other/third", corev1.PodStatus{})
	requests := (&KernelCacheReconciler{}).enqueueKCOnPodUsageChange(t.Context(), &pod)
	require.Equal(t, []reconcile.Request{
		{NamespacedName: types.NamespacedName{Namespace: "team", Name: "first"}},
		{NamespacedName: types.NamespacedName{Namespace: "team", Name: "second"}},
	}, requests)

	done := pod.DeepCopy()
	done.Status = linkerStatus(gpumodel.Decision{Identified: true, KernelCache: "team/first"})
	done.Status.Phase = pod.Status.Phase
	require.True(t, consumerPodPredicate().Update(event.UpdateEvent{ObjectOld: &pod, ObjectNew: done}))
	require.False(t, consumerPodPredicate().Update(event.UpdateEvent{ObjectOld: done, ObjectNew: done.DeepCopy()}))
}

func TestEnqueueKCOnPodUsageChangeRejectsCrossNamespaceReference(t *testing.T) {
	reconciler := &KernelCacheReconciler{}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Annotations: map[string]string{
		constants.KernelCacheUsageAnnotationKey: "other/cache",
	}}}
	if requests := reconciler.enqueueKCOnPodUsageChange(t.Context(), pod); len(requests) != 0 {
		t.Fatalf("expected no request for cross-namespace usage reference, got %#v", requests)
	}
}

func TestEnqueueKCOnPodUsageChangeRefreshesNamespaceWhenAnnotationIsRemoved(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	first := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: "first", Namespace: "team"}}
	second := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: "second", Namespace: "team"}}
	reconciler := &KernelCacheReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(first, second).Build()}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team"}}
	requests := reconciler.enqueueKCOnPodUsageChange(t.Context(), pod)
	if len(requests) != 2 {
		t.Fatalf("expected all KCs in the namespace after annotation removal, got %#v", requests)
	}
}
