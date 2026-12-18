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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// Pods of one revision that run on two GPU models capture two caches, at the same time.
func TestEachGPUModelHasACaptureOfItsOwn(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "on-t4", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	harness.reconcilePod(t, "on-l4", readyStatus(gpumodel.Decision{GPUModel: nvidiaL4, Identified: true}))
	harness.reconcilePod(t, "on-cpu", readyStatus(gpumodel.Decision{Identified: true}))
	harness.reconcilePod(t, "second-on-t4", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))

	image := testTargetImage
	require.Equal(t, map[string]string{teslaT4: image + "-tesla-t4", nvidiaL4: image + "-l4", "": image}, harness.captures(t))
	for pod, want := range map[string]string{
		"on-t4":  image + "-tesla-t4",
		"on-l4":  image + "-l4",
		"on-cpu": image,
		// The capture of its GPU model goes on in the first Pod.
		"second-on-t4": "",
	} {
		require.Equal(t, want, harness.target(t, pod), pod)
	}
}

// Pods of one revision on two CPU models without a GPU capture two caches: compiled CPU kernels
// crash on a CPU that lacks one of their instructions.
func TestEachCPUModelHasACaptureOfItsOwn(t *testing.T) {
	const xeon = "Intel(R) Xeon(R) Platinum 8488C"
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "on-epyc", readyStatus(gpumodel.Decision{CPUModel: testCPU, Identified: true}))
	harness.reconcilePod(t, "on-xeon", readyStatus(gpumodel.Decision{CPUModel: xeon, Identified: true}))
	harness.reconcilePod(t, "on-t4", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	harness.reconcilePod(t, "second-on-epyc", readyStatus(gpumodel.Decision{CPUModel: testCPU, Identified: true}))

	list := &v1alpha1.KernelCacheCaptureList{}
	require.NoError(t, harness.List(t.Context(), list))
	specs := map[string]v1alpha1.KernelCacheCaptureSpec{}
	for _, capture := range list.Items {
		specs[capture.Name] = capture.Spec
	}
	require.Len(t, specs, 3)
	epyc := specs["model-kcc-669889f77f-amd-epyc-7r32"]
	require.Equal(t, testCPU, epyc.CPUModel)
	require.Empty(t, epyc.GPUModel)
	require.Equal(t, testTargetImage+"-amd-epyc-7r32", epyc.TargetImage)
	other := specs[constants.KernelCacheCaptureRevisionName("model", "669889f77f", xeon)]
	require.Equal(t, xeon, other.CPUModel)
	require.NotEqual(t, epyc.TargetImage, other.TargetImage)
	// A GPU capture does not name the CPU next to the GPU.
	require.Empty(t, specs["model-kcc-669889f77f-tesla-t4"].CPUModel)

	require.Equal(t, testTargetImage+"-amd-epyc-7r32", harness.target(t, "on-epyc"))
	require.Equal(t, other.TargetImage, harness.target(t, "on-xeon"))
	// The capture of its CPU model goes on in the first Pod.
	require.Empty(t, harness.target(t, "second-on-epyc"))
}

func TestPodsThatHaveNothingToCapture(t *testing.T) {
	unfinished := linkerStatus(gpumodel.Decision{})
	unfinished.InitContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	for name, status := range map[string]corev1.PodStatus{
		"linker has not finished":      unfinished,
		"Pod is not scheduled":         {},
		"cache was loaded":             linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true, KernelCache: "team/cache"}),
		"GPU model is not known":       linkerStatus(gpumodel.Decision{Message: "the node has several GPU models"}),
		"CPU model is not known":       linkerStatus(gpumodel.Decision{Message: "the node has several CPU models"}),
		"linker of an earlier release": {InitContainerStatuses: []corev1.ContainerStatus{{Name: gpumodel.LinkerContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newCaptureHarness(t)
			harness.reconcilePod(t, "pod", status)
			require.Empty(t, harness.captures(t))
			require.Empty(t, harness.target(t, "pod"))
		})
	}
}

// A capture that exists already decides where its image goes.
func TestExistingCaptureKeepsItsTargetImage(t *testing.T) {
	existing := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "model-kcc-669889f77f-tesla-t4", Namespace: "team", Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "model"}, GPUModel: teslaT4, TargetImage: "registry.example/own:v1",
		},
	}
	harness := newCaptureHarness(t, existing)
	harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	require.Equal(t, "registry.example/own:v1", harness.target(t, "pod"))
}

func TestLinkerFinishedPassesOnce(t *testing.T) {
	running := &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{Name: gpumodel.LinkerContainerName}}}}
	failed := running.DeepCopy()
	failed.Status.InitContainerStatuses[0].State.Terminated = &corev1.ContainerStateTerminated{ExitCode: 1}
	done := &corev1.Pod{Status: linkerStatus(gpumodel.Decision{Identified: true})}
	require.True(t, linkerFinished(event.UpdateEvent{ObjectOld: running, ObjectNew: done}))
	require.True(t, linkerFinished(event.UpdateEvent{ObjectOld: failed, ObjectNew: done}))
	require.False(t, linkerFinished(event.UpdateEvent{ObjectOld: running, ObjectNew: failed}))
	require.False(t, linkerFinished(event.UpdateEvent{ObjectOld: done, ObjectNew: done.DeepCopy()}))
	require.False(t, linkerFinished(event.UpdateEvent{ObjectOld: &corev1.Pod{}, ObjectNew: running}))
}

func TestLinkerReconcilerTellsThePodWhyNoCacheWasLoaded(t *testing.T) {
	tests := []struct {
		name     string
		decision gpumodel.Decision
		want     string
	}{
		{name: "loaded", decision: gpumodel.Decision{GPUModel: teslaT4, Identified: true, KernelCache: "team/cache"}},
		{name: "nothing was mounted", decision: gpumodel.Decision{GPUModel: teslaT4, Identified: true}},
		{
			name:     "another GPU",
			decision: gpumodel.Decision{GPUModel: nvidiaL4, Identified: true, Message: "no kernel cache for NVIDIA L4; the mounted caches are for Tesla T4"},
			want:     "Normal KernelCacheNotLoaded no kernel cache for NVIDIA L4; the mounted caches are for Tesla T4",
		},
		{
			name:     "unknown GPU",
			decision: gpumodel.Decision{Message: "the node has several GPU models 100%"},
			want:     "Warning KernelCacheNotLoaded the node has several GPU models 100%",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			require.NoError(t, corev1.AddToScheme(scheme))
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "team"}, Status: linkerStatus(test.decision)}
			recorder := events.NewFakeRecorder(1)
			reconciler := &KernelCacheLinkerReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build(), Recorder: recorder}
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
			require.NoError(t, err)
			if test.want == "" {
				require.Empty(t, recorder.Events)
				return
			}
			require.Equal(t, test.want, requireRecordedEvent(t, recorder.Events))
		})
	}
}

// Only the nodes with a cache's GPU model count for its status: the others never load it.
func TestKernelCacheCountsTheNodesOfItsGPUModel(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	const slice = "NVIDIA A100-SXM4-80GB MIG 1g.10gb"
	const xeon = "Intel(R) Xeon(R) Platinum 8488C"
	nodes := map[string][]string{
		"t4-a": {teslaT4}, "t4-b": {teslaT4}, "l4": {nvidiaL4}, "mixed": {teslaT4, nvidiaL4}, "cpu": nil, "cpu-xeon": nil, "a100": {"NVIDIA A100-SXM4-80GB"},
	}
	cpus := map[string][]string{"cpu-xeon": {xeon}}
	tests := []struct {
		name   string
		model  string
		cpu    string
		ready  []string
		state  v1alpha1.KernelCacheState
		reason string
		total  int
		want   string
	}{
		{name: "ready on every node that fits", model: teslaT4, ready: []string{"t4-a", "t4-b"}, state: v1alpha1.KernelCacheStateReady, total: 2},
		{name: "one node of two is ready", model: teslaT4, ready: []string{"t4-a"}, total: 2},
		{name: "MIG slice", model: slice, ready: []string{"a100"}, state: v1alpha1.KernelCacheStateReady, total: 1},
		{name: "a GPU cache that names a CPU", model: teslaT4, cpu: xeon, ready: []string{"t4-a", "t4-b"}, state: v1alpha1.KernelCacheStateReady, total: 2},
		{name: "no GPU", cpu: testCPU, ready: []string{"cpu"}, state: v1alpha1.KernelCacheStateReady, total: 1},
		{name: "another CPU", cpu: xeon, ready: []string{"cpu-xeon"}, state: v1alpha1.KernelCacheStateReady, total: 1},
		{name: "no node has the GPU", model: "NVIDIA H100", state: v1alpha1.KernelCacheStatePending, reason: reasonNoNodeWithGPUModel, want: "NVIDIA H100"},
		{name: "no node has the CPU", cpu: "AMD EPYC 9R14", state: v1alpha1.KernelCacheStatePending, reason: reasonNoNodeWithCPUModel, want: "CPUs of the model AMD EPYC 9R14"},
		{name: "a cache that names no model", state: v1alpha1.KernelCacheStatePending, reason: reasonNoNodeWithCPUModel, want: "can be deleted"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cache := capturedCache("cache", someImage("registry.example"))
			cache.Spec.Artifact.GPUModel = test.model
			cache.Spec.Artifact.CPUModel = test.cpu
			builder := fake.NewClientBuilder().WithScheme(scheme)
			ready := &corev1.NodeList{}
			for name, models := range nodes {
				ready.Items = append(ready.Items, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
				nodeCPUs := cpus[name]
				if nodeCPUs == nil {
					nodeCPUs = []string{testCPU}
				}
				node := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.KernelCacheNodeStatus{GPUModels: models, CPUModels: nodeCPUs, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{}}}
				for _, readyNode := range test.ready {
					if readyNode == name {
						node.Status.CacheStatus[cache.Namespace+"/"+cache.Name] = v1alpha1.KernelCacheNodeCacheInfo{
							KernelCacheRef: v1alpha1.NamespacedName{Namespace: cache.Namespace, Name: cache.Name},
							ImageReference: cache.Spec.Artifact.ImageReference,
							Footprints:     cache.Spec.Artifact.Identity.Footprints,
							State:          v1alpha1.KernelCacheNodePreparationStateReady,
						}
					}
				}
				builder.WithObjects(node)
			}
			aggregate, err := (&KernelCacheReconciler{Client: builder.Build()}).aggregateKernelCacheStatus(t.Context(), cache, ready)
			require.NoError(t, err)
			if test.state != "" {
				require.Equal(t, test.state, aggregate.State, aggregate.Message)
			}
			require.Contains(t, aggregate.Message, test.want)
			if test.reason != "" {
				require.Equal(t, test.reason, aggregate.Reason)
			}
			require.Equal(t, test.total, aggregate.NodeCount)
		})
	}
}

// A cache of an earlier release does not say which GPU it is for.
func TestKernelCacheWithoutGPUModelOnGPUNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	node := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "t4"}, Status: v1alpha1.KernelCacheNodeStatus{GPUModels: []string{teslaT4}}}
	reconciler := &KernelCacheReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()}
	aggregate, err := reconciler.aggregateKernelCacheStatus(t.Context(), capturedCache("cache", someImage("registry.example")), &corev1.NodeList{Items: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "t4"}}}})
	require.NoError(t, err)
	require.Equal(t, v1alpha1.KernelCacheStatePending, aggregate.State)
	require.Equal(t, reasonNoNodeWithCPUModel, aggregate.Reason)
	require.Contains(t, aggregate.Message, "names neither the GPU model nor the CPU model")
	require.Contains(t, aggregate.Message, "can be deleted")

	// A cache made by hand has no Deployment that captures again.
	handMade := capturedCache("hand-made", someImage("registry.example"))
	handMade.Annotations = nil
	aggregate, err = reconciler.aggregateKernelCacheStatus(t.Context(), handMade, &corev1.NodeList{Items: []corev1.Node{{ObjectMeta: metav1.ObjectMeta{Name: "t4"}}}})
	require.NoError(t, err)
	require.Equal(t, reasonNoNodeWithCPUModel, aggregate.Reason)
	require.Contains(t, aggregate.Message, "create it again with spec.artifact.gpuModel or spec.artifact.cpuModel")
	require.NotContains(t, aggregate.Message, "Deployment")
}
