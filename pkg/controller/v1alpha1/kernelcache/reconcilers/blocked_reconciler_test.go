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
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/blocked"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// blockedHarness has a Pod of the Deployment vllm with a cache, on node-a.
type blockedHarness struct {
	t          *testing.T
	client     client.Client
	reconciler *KernelCacheBlockedPodReconciler
	recorder   *events.FakeRecorder
	pod        *corev1.Pod
	now        time.Time
}

func newBlockedHarness(t *testing.T, funcs interceptor.Funcs) *blockedHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "vllm", Namespace: "team", UID: "deployment-uid"}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "vllm-1", Namespace: "team", UID: "replicaset-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vllm-1-a", Namespace: "team", UID: "pod-uid",
			Labels:          map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "1"},
			Annotations:     map[string]string{constants.KernelCacheUsageAnnotationKey: "team/cache"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: corev1.PodSpec{
			NodeName:       "node-a",
			InitContainers: []corev1.Container{{Name: gpumodel.LinkerContainerName}},
			Containers:     []corev1.Container{{Name: "vllm"}},
		},
	}
	workload.Record(pod, "vllm")
	node := &v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}, Status: v1alpha1.KernelCacheNodeStatus{
		CacheStatus: map[string]v1alpha1.KernelCacheNodeCacheInfo{
			"team/cache": {State: v1alpha1.KernelCacheNodePreparationStateReady},
			"team/other": {State: v1alpha1.KernelCacheNodePreparationStateError, Message: "not a cache of the Pod"},
		},
	}}
	harness := &blockedHarness{t: t, recorder: events.NewFakeRecorder(10), pod: pod, now: time.Now()}
	harness.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(deployment, replicaSet, pod, node).WithInterceptorFuncs(funcs).Build()
	harness.reconciler = &KernelCacheBlockedPodReconciler{
		Client: harness.client, Reader: harness.client, Recorder: harness.recorder, Memory: blocked.NewMemory(),
		now: func() time.Time { return harness.now },
	}
	return harness
}

func (h *blockedHarness) reconcile() reconcile.Result {
	h.t.Helper()
	result, err := h.reconciler.Reconcile(h.t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(h.pod)})
	require.NoError(h.t, err)
	return result
}

// linker sets the state of the Pod's linker.
func (h *blockedHarness) linker(state corev1.ContainerState) {
	h.t.Helper()
	require.NoError(h.t, h.client.Get(h.t.Context(), client.ObjectKeyFromObject(h.pod), h.pod))
	h.pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gpumodel.LinkerContainerName, State: state}}
	require.NoError(h.t, h.client.Status().Update(h.t.Context(), h.pod))
}

func (h *blockedHarness) exists() bool {
	h.t.Helper()
	err := h.client.Get(h.t.Context(), client.ObjectKeyFromObject(h.pod), &corev1.Pod{})
	require.NoError(h.t, client.IgnoreNotFound(err))
	return err == nil
}

func (h *blockedHarness) held() bool {
	_, held := h.reconciler.Memory.Held(blocked.Key("team", "vllm", "1"))
	return held
}

var (
	noImage    = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "Back-off pulling image: not found"}}
	linkerDone = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
)

func TestBlockedPodIsReplaced(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	harness.linker(noImage)

	// The next Pods go without the kernel cache at once. This one gets some time.
	require.Equal(t, time.Minute, harness.reconcile().RequeueAfter)
	require.True(t, harness.held())
	harness.now = harness.now.Add(40 * time.Second)
	require.Equal(t, 20*time.Second, harness.reconcile().RequeueAfter)
	require.True(t, harness.exists())
	require.Empty(t, harness.recorder.Events)

	harness.now = harness.now.Add(20 * time.Second)
	require.Zero(t, harness.reconcile())
	require.False(t, harness.exists())
	require.True(t, harness.held(), "its replacement starts without the kernel cache")
	event := <-harness.recorder.Events
	require.Contains(t, event, "Warning KernelCacheBlockedPod Pod vllm-1-a does not start with the kernel cache on node node-a, and is replaced by one without it.")
	require.Contains(t, event, "not found")

	harness.reconcile()
	require.Empty(t, harness.reconciler.since)
}

// A registry that restarts costs neither the Pod nor its cache.
func TestPodThatStartsAfterAllStays(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	harness.linker(noImage)
	harness.reconcile()
	require.True(t, harness.held())

	// Between two tries the kubelet shows no reason.
	harness.linker(corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}})
	require.Equal(t, time.Minute, harness.reconcile().RequeueAfter)
	require.True(t, harness.held())
	harness.linker(linkerDone)
	require.Zero(t, harness.reconcile())
	require.True(t, harness.held(), "the runtime mounts the caches as well")
	harness.pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	require.NoError(t, harness.client.Status().Update(t.Context(), harness.pod))
	harness.now = harness.now.Add(5 * time.Minute)
	require.Zero(t, harness.reconcile())
	require.False(t, harness.held())
	require.Empty(t, harness.reconciler.since)
	require.True(t, harness.exists())
}

// The kubelet mounts the volumes of a Pod before it says anything about the linker. If the node cannot
// get one of the Pod's caches, there is no need to wait for that.
func TestPodOnANodeWithoutItsCacheIsReplaced(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	require.Equal(t, time.Minute, harness.reconcile().RequeueAfter, "the node can fail later, which changes nothing about the Pod")
	require.False(t, harness.held())

	node := &v1alpha1.KernelCacheNode{}
	require.NoError(t, harness.client.Get(t.Context(), client.ObjectKey{Name: "node-a"}, node))
	node.Status.CacheStatus["team/cache"] = v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStateError, Message: "x509: unknown authority"}
	require.NoError(t, harness.client.Update(t.Context(), node))
	harness.reconcile()
	require.True(t, harness.held())
	harness.now = harness.now.Add(time.Minute)
	harness.reconcile()
	require.False(t, harness.exists())
	require.Contains(t, <-harness.recorder.Events, "the node cannot get KernelCache team/cache: x509: unknown authority")
}

// A cache can link and still break the runtime, such as with kernels that its CPU cannot run.
func TestPodWhoseRuntimeCrashesWithItsCacheIsReplaced(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	const source = "kernel-cache-source-0"
	harness.pod.Spec.Volumes = []corev1.Volume{{Name: source, VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "registry.example/cache"}}}}
	harness.pod.Spec.InitContainers[0].VolumeMounts = []corev1.VolumeMount{{Name: source}}
	harness.pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{Name: source}}
	require.NoError(t, harness.client.Update(t.Context(), harness.pod))
	harness.linker(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: `{"identified": true, "kernelCache": "team/cache"}`}})
	crash := func(restarts int32) {
		harness.pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm", RestartCount: restarts, State: corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"},
		}}}
		require.NoError(t, harness.client.Status().Update(t.Context(), harness.pod))
	}
	crash(2)
	harness.reconcile()
	require.True(t, harness.exists())
	require.False(t, harness.held())

	crash(3)
	harness.reconcile()
	require.False(t, harness.exists())
	require.True(t, harness.held())
	require.Contains(t, <-harness.recorder.Events, "the container vllm crashed 4 times with KernelCache team/cache")
}

func TestPodsThatAreNotReplaced(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*testing.T, *blockedHarness)
		held   bool
	}{
		"a Pod without an owner, which nobody would create again": {change: func(t *testing.T, h *blockedHarness) {
			h.pod.OwnerReferences = nil
			require.NoError(t, h.client.Update(t.Context(), h.pod))
		}, held: true},
		"a Pod that is being deleted": {change: func(t *testing.T, h *blockedHarness) {
			h.pod.Finalizers = []string{"example/keep"}
			require.NoError(t, h.client.Update(t.Context(), h.pod))
			require.NoError(t, h.client.Delete(t.Context(), h.pod))
		}, held: true},
		"a Pod whose linker the kubelet stopped to delete it": {change: func(t *testing.T, h *blockedHarness) {
			h.pod.Finalizers = []string{"example/keep"}
			require.NoError(t, h.client.Update(t.Context(), h.pod))
			require.NoError(t, h.client.Delete(t.Context(), h.pod))
			h.linker(corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 143}})
		}},
		"a Pod that failed": {change: func(t *testing.T, h *blockedHarness) {
			h.pod.Status.Phase = corev1.PodFailed
			require.NoError(t, h.client.Status().Update(t.Context(), h.pod))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newBlockedHarness(t, interceptor.Funcs{})
			harness.linker(noImage)
			test.change(t, harness)
			harness.reconcile()
			harness.now = harness.now.Add(time.Hour)
			harness.reconcile()
			require.Equal(t, test.held, harness.held())
			require.True(t, harness.exists())
			require.Empty(t, harness.recorder.Events)
		})
	}
}

// The cache of the manager can be behind: what the API server has decides.
func TestPodThatJustStartedIsNotReplaced(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	harness.linker(linkerDone)
	stale := harness.pod.DeepCopy()
	stale.Status.InitContainerStatuses[0].State = noImage
	harness.reconciler.Client = interceptor.NewClient(harness.client.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if pod, ok := object.(*corev1.Pod); ok {
				stale.DeepCopyInto(pod)
				return nil
			}
			return c.Get(ctx, key, object, options...)
		},
	})
	harness.reconcile()
	harness.now = harness.now.Add(time.Hour)
	harness.reconcile()
	require.True(t, harness.exists())
	require.Empty(t, harness.recorder.Events)
}

// Every replica of the controller sees a blocked Pod. The first one deletes it and tells.
func TestReplacedPodIsReportedOnce(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		fail bool
	}{
		"another replica was faster":      {err: apierrors.NewNotFound(corev1.Resource("pods"), "vllm-1-a")},
		"the Pod changed in the meantime": {err: apierrors.NewConflict(corev1.Resource("pods"), "vllm-1-a", errors.New("changed")), fail: true},
		"the controller may not":          {err: apierrors.NewForbidden(corev1.Resource("pods"), "vllm-1-a", errors.New("rbac")), fail: true},
	} {
		t.Run(name, func(t *testing.T) {
			var options client.DeleteOptions
			harness := newBlockedHarness(t, interceptor.Funcs{Delete: func(_ context.Context, _ client.WithWatch, _ client.Object, opts ...client.DeleteOption) error {
				options.ApplyOptions(opts)
				return test.err
			}})
			harness.linker(noImage)
			harness.reconcile()
			harness.now = harness.now.Add(time.Minute)
			_, err := harness.reconciler.Reconcile(t.Context(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(harness.pod)})
			require.Equal(t, test.fail, err != nil, err)
			require.Empty(t, harness.recorder.Events)
			require.Equal(t, harness.pod.UID, *options.Preconditions.UID)
			require.Equal(t, harness.pod.ResourceVersion, *options.Preconditions.ResourceVersion)
		})
	}
}

// The Pods of a StatefulSet keep their names. A new one gets its own time.
func TestReplacementWithTheSameNameGetsItsOwnTime(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	harness.linker(noImage)
	harness.reconcile()
	harness.now = harness.now.Add(59 * time.Second)
	replacement := harness.pod.DeepCopy()
	require.NoError(t, harness.client.Delete(t.Context(), harness.pod))
	replacement.ResourceVersion, replacement.UID = "", "another-uid"
	require.NoError(t, harness.client.Create(t.Context(), replacement))
	harness.pod = replacement
	harness.linker(noImage)
	require.Equal(t, time.Minute, harness.reconcile().RequeueAfter)
	harness.now = harness.now.Add(time.Second)
	harness.reconcile()
	require.True(t, harness.exists())
}

// The webhook remembers the Pods of StatefulSets that it admitted, until the controller sees them.
func TestReconcileTellsTheMemoryThatAPodExists(t *testing.T) {
	harness := newBlockedHarness(t, interceptor.Funcs{})
	name := client.ObjectKeyFromObject(harness.pod)
	harness.reconciler.Memory.Admitted(name)
	harness.reconcile()
	require.False(t, harness.reconciler.Memory.NotCreated(name))

	// A Pod that is gone when the controller gets to it existed.
	harness.reconciler.Memory.Admitted(name)
	require.NoError(t, harness.client.Delete(t.Context(), harness.pod))
	harness.reconcile()
	require.False(t, harness.reconciler.Memory.NotCreated(name))
}
