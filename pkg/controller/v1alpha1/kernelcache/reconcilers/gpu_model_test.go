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
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
)

const (
	teslaT4  = "Tesla T4"
	nvidiaL4 = "NVIDIA L4"
)

// linkerStatus is the status of a Pod whose linker finished with a decision.
func linkerStatus(decision gpumodel.Decision) corev1.PodStatus {
	message, err := json.Marshal(decision)
	if err != nil {
		panic(err)
	}
	return corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{
		Name:  gpumodel.LinkerContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message)}},
	}}}
}

// captureHarness is one revision of a Deployment whose Pods capture.
type captureHarness struct {
	*KernelCacheCaptureControllerReconciler
	replicaSet *appsv1.ReplicaSet
	clientset  *kubernetesfake.Clientset
}

func newCaptureHarness(t *testing.T, objects ...client.Object) *captureHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, v1alpha1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "model-669889f77f", Namespace: "team", UID: "replicaset-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	objects = append(objects, deployment, replicaSet,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data:       map[string]string{"kernelcache": `{"enabled":true}`},
		})
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.KernelCacheCapture{}).Build()
	clientset := kubernetesfake.NewSimpleClientset()
	clientset.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenRequest).DeepCopy()
		request.Status.Token = "reporter-token"
		request.Status.ExpirationTimestamp = metav1.NewTime(time.Now().Add(10 * time.Minute))
		return true, request, nil
	})
	return &captureHarness{
		KernelCacheCaptureControllerReconciler: &KernelCacheCaptureControllerReconciler{
			Client: k8sClient, Reader: k8sClient, Clientset: clientset, Recorder: events.NewFakeRecorder(4),
			OperatorNamespace: "localmodelcache", OperatorServiceAccount: "operator",
		},
		replicaSet: replicaSet,
		clientset:  clientset,
	}
}

// reconcilePod adds a Pod of the revision, as the webhook makes it, and reconciles it.
func (h *captureHarness) reconcilePod(t *testing.T, name string, status corev1.PodStatus) {
	t.Helper()
	config, err := captureconfig.MarshalCaptureConfig(newTestCaptureConfig("model-kcc-669889f77f", name))
	require.NoError(t, err)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "team", UID: types.UID(name),
			Labels:          map[string]string{constants.KernelCacheWorkloadLabelKey: "model", "pod-template-hash": "669889f77f"},
			Annotations:     map[string]string{reporter.AccessSecretAnnotation: reporter.SecretName(name)},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(h.replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec:   corev1.PodSpec{NodeName: "gpu-node", Containers: []corev1.Container{{Name: "mcv", Env: []corev1.EnvVar{{Name: captureconfig.CaptureConfigEnv, Value: config}}}}},
		Status: status,
	}
	require.NoError(t, h.Create(t.Context(), pod))
	_, err = h.clientset.CoreV1().Pods("team").Create(t.Context(), pod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
	_, err = h.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
	require.NoError(t, err)
}

// captures returns the target images of the captures by their GPU model.
func (h *captureHarness) captures(t *testing.T) map[string]string {
	t.Helper()
	list := &v1alpha1.KernelCacheCaptureList{}
	require.NoError(t, h.List(t.Context(), list))
	images := map[string]string{}
	for _, capture := range list.Items {
		images[capture.Spec.GPUModel] = capture.Spec.TargetImage
	}
	return images
}

// access returns what a Pod may report to, or nil when it was granted nothing.
func (h *captureHarness) access(t *testing.T, pod string) *reporter.Target {
	t.Helper()
	secrets, err := h.clientset.CoreV1().Secrets("team").List(t.Context(), metav1.ListOptions{})
	require.NoError(t, err)
	for _, secret := range secrets.Items {
		if secret.Name == reporter.SecretName(pod) {
			credential := &reporter.Credential{}
			require.NoError(t, json.Unmarshal(secret.Data[reporter.AccessKey], credential))
			return &credential.Target
		}
	}
	return nil
}

// Pods of one revision that run on two GPU models capture two caches, at the same time.
func TestEachGPUModelHasACaptureOfItsOwn(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "on-t4", linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	harness.reconcilePod(t, "on-l4", linkerStatus(gpumodel.Decision{GPUModel: nvidiaL4, Identified: true}))
	harness.reconcilePod(t, "on-cpu", linkerStatus(gpumodel.Decision{Identified: true}))
	harness.reconcilePod(t, "second-on-t4", linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))

	const image = "registry.example/team/cache:session"
	require.Equal(t, map[string]string{teslaT4: image + "-tesla-t4", nvidiaL4: image + "-l4", "": image}, harness.captures(t))
	for pod, want := range map[string]reporter.Target{
		"on-t4":        {CaptureName: "model-kcc-669889f77f-tesla-t4", TargetImage: image + "-tesla-t4"},
		"on-l4":        {CaptureName: "model-kcc-669889f77f-l4", TargetImage: image + "-l4"},
		"on-cpu":       {CaptureName: "model-kcc-669889f77f", TargetImage: image},
		"second-on-t4": {CaptureName: "model-kcc-669889f77f-tesla-t4", TargetImage: image + "-tesla-t4"},
	} {
		require.Equal(t, &want, harness.access(t, pod), pod)
	}
}

func TestPodsThatHaveNothingToCapture(t *testing.T) {
	unfinished := linkerStatus(gpumodel.Decision{})
	unfinished.InitContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	for name, status := range map[string]corev1.PodStatus{
		"linker has not finished":      unfinished,
		"Pod is not scheduled":         {},
		"cache was loaded":             linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true, KernelCache: "team/cache"}),
		"GPU model is not known":       linkerStatus(gpumodel.Decision{Message: "the node has several GPU models"}),
		"linker of an earlier release": {InitContainerStatuses: []corev1.ContainerStatus{{Name: gpumodel.LinkerContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newCaptureHarness(t)
			harness.reconcilePod(t, "pod", status)
			require.Empty(t, harness.captures(t))
			require.Nil(t, harness.access(t, "pod"))
		})
	}
}

// A capture that exists already decides where its image goes.
func TestExistingCaptureKeepsItsTargetImage(t *testing.T) {
	existing := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "model-kcc-669889f77f-tesla-t4", Namespace: "team", Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef: v1alpha1.KernelCacheSourceRef{Kind: constants.KernelCacheWorkloadKind, Name: "model"}, GPUModel: teslaT4, TargetImage: "registry.example/own:v1",
		},
	}
	harness := newCaptureHarness(t, existing)
	harness.reconcilePod(t, "pod", linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	require.Equal(t, &reporter.Target{CaptureName: existing.Name, TargetImage: "registry.example/own:v1"}, harness.access(t, "pod"))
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
	nodes := map[string][]string{
		"t4-a": {teslaT4}, "t4-b": {teslaT4}, "l4": {nvidiaL4}, "mixed": {teslaT4, nvidiaL4}, "cpu": nil, "a100": {"NVIDIA A100-SXM4-80GB"},
	}
	tests := []struct {
		name  string
		model string
		ready []string
		state v1alpha1.KernelCacheState
		total int
		want  string
	}{
		{name: "ready on every node that fits", model: teslaT4, ready: []string{"t4-a", "t4-b"}, state: v1alpha1.KernelCacheStateReady, total: 2},
		{name: "one node of two is ready", model: teslaT4, ready: []string{"t4-a"}, total: 2},
		{name: "MIG slice", model: slice, ready: []string{"a100"}, state: v1alpha1.KernelCacheStateReady, total: 1},
		{name: "no GPU", ready: []string{"cpu"}, state: v1alpha1.KernelCacheStateReady, total: 1},
		{name: "no node has the GPU", model: "NVIDIA H100", state: v1alpha1.KernelCacheStatePending, want: "NVIDIA H100"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cache := capturedCache("cache", someImage("registry.example"))
			cache.Spec.Artifact.GPUModel = test.model
			builder := fake.NewClientBuilder().WithScheme(scheme)
			ready := &corev1.NodeList{}
			for name, models := range nodes {
				ready.Items = append(ready.Items, corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}})
				node := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: v1alpha1.KernelCacheNodeStatus{GPUModels: models, CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{}}}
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
	require.Equal(t, reasonNoNodeWithGPUModel, aggregate.Reason)
	require.Contains(t, aggregate.Message, "can be deleted")
}
