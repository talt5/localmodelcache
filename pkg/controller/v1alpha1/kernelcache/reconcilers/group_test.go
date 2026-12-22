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
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

const lwsTestRevision = "5d8c7f9b6"

// testLeaderRuntimeHash is the runtime hash that the webhook recorded for the test group's leader.
var testLeaderRuntimeHash = sha("leader runtime")

// optedInLeaderWorkerSet is a LeaderWorkerSet in groups of 2, whose two templates opt into the
// kernel cache.
func optedInLeaderWorkerSet(name, namespace string) *unstructured.Unstructured {
	leaderWorkerSet := &unstructured.Unstructured{}
	leaderWorkerSet.SetGroupVersionKind(workload.LeaderWorkerSetGVK)
	leaderWorkerSet.SetNamespace(namespace)
	leaderWorkerSet.SetName(name)
	leaderWorkerSet.SetUID(types.UID(name + "-lws-uid"))
	optIn := map[string]any{constants.KernelCacheSupportedAnnotationKey: "true"}
	if err := unstructured.SetNestedField(leaderWorkerSet.Object, map[string]any{
		"size":           int64(2),
		"leaderTemplate": map[string]any{"metadata": map[string]any{"annotations": optIn}},
		"workerTemplate": map[string]any{"metadata": map[string]any{"annotations": optIn}},
	}, "spec", "leaderWorkerTemplate"); err != nil {
		panic(err)
	}
	return leaderWorkerSet
}

// groupHarness is a captureHarness with the LeaderWorkerSet model, whose first group of 2 is the
// leader model-0 and the worker model-0-1.
type groupHarness struct {
	*captureHarness
	leaderWorkerSet *unstructured.Unstructured
}

func newGroupHarness(t *testing.T) *groupHarness {
	t.Helper()
	leaderWorkerSet := optedInLeaderWorkerSet("model", "team")
	leaderSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "model", UID: "leader-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leaderWorkerSet, workload.LeaderWorkerSetGVK)},
	}}
	// The leader model-0 has the UID model-0.
	workerSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "model-0", UID: "worker-set-uid",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "model-0", UID: "model-0", Controller: ptr.To(true)}},
	}}
	return &groupHarness{
		captureHarness:  newCaptureHarness(t, leaderWorkerSet, leaderSet, workerSet),
		leaderWorkerSet: leaderWorkerSet,
	}
}

// groupTargetImage is where the webhook sends the captures of a place in the test group.
func groupTargetImage(index int32) string {
	return "registry.example/team/kernel-cache-model:" + constants.KernelCacheGroupRevisionID(lwsTestRevision, index)
}

// groupPod is the Pod of the first group of model at a place, as LWS and the webhook make it.
func (h *groupHarness) groupPod(t *testing.T, index int32, status corev1.PodStatus) *corev1.Pod {
	t.Helper()
	name := "model-0"
	if index > 0 {
		name += "-" + strconv.Itoa(int(index))
	}
	pod := h.capturePod(t, name, status)
	plan := testPlan()
	plan.TargetImage = groupTargetImage(index)
	plan.RuntimeInfo.LeaderRuntimeHash = testLeaderRuntimeHash
	encoded, err := captureconfig.MarshalPlan(plan)
	require.NoError(t, err)
	pod.Spec.InitContainers[0].Env = []corev1.EnvVar{{Name: captureconfig.PlanEnv, Value: encoded}}
	pod.Labels = map[string]string{
		constants.KernelCacheWorkloadLabelKey: "model",
		workload.LeaderWorkerSetNameLabel:     "model",
		workload.LeaderWorkerSetRevisionLabel: lwsTestRevision,
		workload.LeaderWorkerSetGroupKeyLabel: "key-0",
	}
	pod.Annotations["leaderworkerset.sigs.k8s.io/size"] = "2"
	require.NoError(t, workload.RecordGroup(pod, &workload.GroupRecord{Size: 2, WorkerIndex: index, LeaderRuntimeHash: testLeaderRuntimeHash}))
	if index == 0 {
		pod.Labels[leaderWorkerIndexLabel] = "0"
		pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "model", UID: "leader-set-uid", Controller: ptr.To(true)}}
		return pod
	}
	pod.Labels[appsv1.PodIndexLabel] = strconv.Itoa(int(index))
	pod.Annotations["leaderworkerset.sigs.k8s.io/leader-name"] = "model-0"
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "model-0", UID: "worker-set-uid", Controller: ptr.To(true)}}
	// A worker serves nothing and has no probe.
	pod.Spec.Containers[0].ReadinessProbe = nil
	return pod
}

// runningStatus is the status of a Pod whose runtime runs, without a probe that says it is ready.
func runningStatus(decision gpumodel.Decision) corev1.PodStatus {
	status := readyStatus(decision)
	status.ContainerStatuses[0].Ready = false
	return status
}

// Each place in a group captures the kernels of its own ranks, into a capture of its own that the
// LeaderWorkerSet owns, since LWS keeps no old revisions.
func TestCaptureControllerCapturesEachPlaceOfAGroup(t *testing.T) {
	harness := newGroupHarness(t)
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	require.Equal(t, captureCheckInterval, harness.reconcile(t, "model-0").RequeueAfter)
	harness.addPod(t, harness.groupPod(t, 1, runningStatus(t4)))
	require.Equal(t, captureCheckInterval, harness.reconcile(t, "model-0-1").RequeueAfter)

	for _, place := range []struct {
		index int32
		pod   string
	}{{0, "model-0"}, {1, "model-0-1"}} {
		pod := place.pod
		capture := harness.capture(t, "model-kcc-"+constants.KernelCacheGroupRevisionID(lwsTestRevision, place.index)+"-tesla-t4")
		require.Equal(t, v1alpha1.KernelCacheSourceRef{Kind: workload.KindLeaderWorkerSet, Name: "model"}, capture.Spec.SourceRef)
		require.Equal(t, &v1alpha1.KernelCacheCaptureGroup{Size: 2, WorkerIndex: place.index}, capture.Spec.Group)
		require.Equal(t, groupTargetImage(place.index)+"-tesla-t4", capture.Spec.TargetImage)
		require.Equal(t, []metav1.OwnerReference{{
			APIVersion: "leaderworkerset.x-k8s.io/v1", Kind: "LeaderWorkerSet", Name: "model", UID: "model-lws-uid",
			Controller: ptr.To(true), BlockOwnerDeletion: ptr.To(false),
		}}, capture.OwnerReferences)
		require.Equal(t, pod, capture.Status.ActiveSession.PodName)
		container, _ := harness.captureContainer(t, pod)
		require.NotNil(t, container)
	}
}

// A worker serves nothing, so it captures once its leader is ready: vLLM's leader is ready only
// after every node of the group compiled.
func TestWorkersCaptureOnceTheirLeaderIsReady(t *testing.T) {
	harness := newGroupHarness(t)
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness.addPod(t, harness.groupPod(t, 0, runningStatus(t4)))
	harness.addPod(t, harness.groupPod(t, 1, runningStatus(t4)))

	require.Equal(t, captureCheckInterval, harness.reconcile(t, "model-0-1").RequeueAfter, "a worker looks again in a while")
	capture := harness.capture(t, "model-kcc-"+lwsTestRevision+"-w1-tesla-t4")
	require.Nil(t, capture.Status.ActiveSession)
	container, _ := harness.captureContainer(t, "model-0-1")
	require.Nil(t, container)

	// The leader becomes ready, which brings its workers back.
	harness.updatePod(t, "model-0", func(pod *corev1.Pod) { pod.Status = readyStatus(t4) })
	leader := harness.pod(t, "model-0")
	require.Equal(t, []reconcile.Request{{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model-0-1"}}},
		groupWorkerRequests(t.Context(), harness.Client, leader))
	harness.reconcile(t, "model-0-1")
	require.Equal(t, "model-0-1", harness.capture(t, capture.Name).Status.ActiveSession.PodName)
}

// A worker whose runtime does not run yet has compiled nothing, whatever its leader says.
func TestWorkersCaptureOnlyWhileTheirRuntimeRuns(t *testing.T) {
	harness := newGroupHarness(t)
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	waiting := runningStatus(t4)
	waiting.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	harness.addPod(t, harness.groupPod(t, 1, waiting))
	harness.reconcile(t, "model-0-1")
	require.Nil(t, harness.capture(t, "model-kcc-"+lwsTestRevision+"-w1-tesla-t4").Status.ActiveSession)
}

func TestGroupWorkerRequests(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	pod := func(name, set, key, index string) *corev1.Pod {
		labels := map[string]string{workload.LeaderWorkerSetNameLabel: set, workload.LeaderWorkerSetGroupKeyLabel: key}
		if index != "" {
			labels[leaderWorkerIndexLabel] = index
		}
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, Labels: labels}}
	}
	leader := pod("model-0", "model", "key-0", "0")
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		leader,
		pod("model-0-1", "model", "key-0", ""),
		pod("model-0-2", "model", "key-0", "2"),
		pod("model-1-1", "model", "key-1", ""),
		pod("other-0-1", "other", "key-0", ""),
		pod("stray", "model", "", ""),
	).Build()

	names := make([]string, 0, 2)
	for _, request := range groupWorkerRequests(t.Context(), k8sClient, leader) {
		names = append(names, request.Name)
	}
	require.ElementsMatch(t, []string{"model-0-1", "model-0-2"}, names)
	require.Empty(t, groupWorkerRequests(t.Context(), k8sClient, pod("model-0-1", "model", "key-0", "1")), "a worker leads nothing")
	require.Empty(t, groupWorkerRequests(t.Context(), k8sClient, pod("model-0", "model", "", "0")), "a leader without a group key")
}

func TestGroupLeaderStatusChanged(t *testing.T) {
	leader := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{workload.LeaderWorkerSetNameLabel: "model", leaderWorkerIndexLabel: "0"}}}
	ready := leader.DeepCopy()
	ready.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	worker := leader.DeepCopy()
	worker.Labels[leaderWorkerIndexLabel] = "1"
	readyWorker := ready.DeepCopy()
	readyWorker.Labels[leaderWorkerIndexLabel] = "1"
	plain := ready.DeepCopy()
	delete(plain.Labels, workload.LeaderWorkerSetNameLabel)

	predicate := groupLeaderStatusChanged()
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: leader, ObjectNew: ready}))
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: ready, ObjectNew: ready.DeepCopy()}), "the status did not change")
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: worker, ObjectNew: readyWorker}))
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: leader, ObjectNew: plain}), "not a Pod of a LeaderWorkerSet")
	require.False(t, predicate.Create(event.CreateEvent{Object: ready}))
	require.False(t, predicate.Delete(event.DeleteEvent{Object: ready}))
}

// The registry access of a namespace follows the LeaderWorkerSets whose Pods capture too.
func TestTokenRequesterBindingRequestsEnqueueLeaderWorkerSets(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	notOptedIn := optedInLeaderWorkerSet("plain", "team")
	unstructured.RemoveNestedField(notOptedIn.Object, "spec", "leaderWorkerTemplate", "leaderTemplate")
	unstructured.RemoveNestedField(notOptedIn.Object, "spec", "leaderWorkerTemplate", "workerTemplate")
	workersOnly := optedInLeaderWorkerSet("workers", "team")
	unstructured.RemoveNestedField(workersOnly.Object, "spec", "leaderWorkerTemplate", "leaderTemplate")
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		optedInLeaderWorkerSet("model", "team"), notOptedIn, workersOnly, optedInLeaderWorkerSet("other", "other"),
	).Build()
	r := &KernelCacheCaptureControllerReconciler{Client: c, Reader: c}

	requests := r.tokenRequesterBindingRequests(t.Context(), &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: registryauth.TokenRequesterRole, Namespace: "team",
	}})
	require.ElementsMatch(t, []ctrl.Request{
		{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}},
		{NamespacedName: client.ObjectKey{Namespace: "team", Name: "workers"}},
	}, requests)
}

func TestLeaderWorkerSetCaptureEnabled(t *testing.T) {
	config := kernelcacheconfigForTest
	leaderWorkerSet := optedInLeaderWorkerSet("model", "team")
	require.False(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config), "the default leaves out the capture")
	config.DefaultSidecarInjection = true
	require.True(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config))
	require.NoError(t, unstructured.SetNestedField(leaderWorkerSet.Object, "false",
		"spec", "leaderWorkerTemplate", "leaderTemplate", "metadata", "annotations", constants.KernelCacheSidecarInjectionAnnotationKey))
	require.True(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config), "the workers capture")
	require.NoError(t, unstructured.SetNestedField(leaderWorkerSet.Object, "false",
		"spec", "leaderWorkerTemplate", "workerTemplate", "metadata", "annotations", constants.KernelCacheSidecarInjectionAnnotationKey))
	require.False(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config))

	// The webhook reads the annotations in any case.
	annotate := func(key string, value any) {
		t.Helper()
		for _, template := range []string{"leaderTemplate", "workerTemplate"} {
			require.NoError(t, unstructured.SetNestedField(leaderWorkerSet.Object, value, "spec", "leaderWorkerTemplate", template, "metadata", "annotations", key))
		}
	}
	config.DefaultSidecarInjection = false
	annotate(constants.KernelCacheSupportedAnnotationKey, "True")
	annotate(constants.KernelCacheSidecarInjectionAnnotationKey, "True")
	require.True(t, kernelCacheLeaderWorkerSet(leaderWorkerSet))
	require.True(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config))
	annotate(constants.KernelCacheSupportedAnnotationKey, "false")
	require.False(t, kernelCacheLeaderWorkerSet(leaderWorkerSet))
	require.False(t, leaderWorkerSetCaptureEnabled(leaderWorkerSet, &config), "without the opt-in, wanting to capture is not enough")

	deleted := optedInLeaderWorkerSet("model", "team")
	deleted.SetDeletionTimestamp(ptr.To(metav1.Now()))
	require.False(t, leaderWorkerSetCaptureEnabled(deleted, &config), "a LeaderWorkerSet that is being deleted")
}

// A cluster without LWS has no LeaderWorkerSets, which changes nothing for Deployments.
func TestListLeaderWorkerSetsWithoutLWS(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(optedInDeployment("model", "team")).
		WithInterceptorFuncs(interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*unstructured.UnstructuredList); ok {
				return &meta.NoKindMatchError{GroupKind: workload.LeaderWorkerSetGVK.GroupKind(), SearchedVersions: []string{"v1"}}
			}
			return c.List(ctx, list, opts...)
		}}).Build()
	leaderWorkerSets, err := listLeaderWorkerSets(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, leaderWorkerSets)
	r := &KernelCacheCaptureControllerReconciler{Client: c, Reader: c}
	requests := r.tokenRequesterBindingRequests(t.Context(), &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: registryauth.TokenRequesterRole, Namespace: "team",
	}})
	require.Equal(t, []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}}}, requests)
}

// A capture for another place of the group, by its name the place's own, is not used: a cache
// from it would hold the kernels of other ranks.
func TestCaptureOfAnotherPlaceIsNotUsed(t *testing.T) {
	harness := newGroupHarness(t)
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	name := "model-kcc-" + lwsTestRevision + "-w1-tesla-t4"
	require.NoError(t, harness.Create(t.Context(), &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}},
		Spec: v1alpha1.KernelCacheCaptureSpec{
			SourceRef:   v1alpha1.KernelCacheSourceRef{Kind: workload.KindLeaderWorkerSet, Name: "model"},
			GPUModel:    teslaT4,
			Group:       &v1alpha1.KernelCacheCaptureGroup{Size: 2, WorkerIndex: 0},
			TargetImage: groupTargetImage(1) + "-tesla-t4",
			CachePaths:  testPlan().CachePaths,
		},
	}))
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	harness.addPod(t, harness.groupPod(t, 1, runningStatus(t4)))
	harness.reconcile(t, "model-0-1")
	require.Nil(t, harness.capture(t, name).Status.ActiveSession)
	container, _ := harness.captureContainer(t, "model-0-1")
	require.Nil(t, container)
	require.Contains(t, requireRecordedEvent(t, harness.Recorder.(*events.FakeRecorder).Events), "CaptureNotUsed")
}

// The capture reconciler completes the capture of a worker with the identity of its place: the
// group, and its leader's runtime, which with Ray tells the worker what to compile.
func TestCaptureReconcilerCompletesTheCaptureOfAWorker(t *testing.T) {
	harness := newGroupHarness(t)
	t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
	harness.addPod(t, harness.groupPod(t, 1, runningStatus(t4)))
	harness.reconcile(t, "model-0-1")
	name := "model-kcc-" + lwsTestRevision + "-w1-tesla-t4"
	image := "registry.example/team/kernel-cache-model@sha256:" + strings.Repeat("b", 64)
	harness.endCapture(t, "model-0-1", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"` + image + `","cacheSizeBytes":1}`})
	harness.reconcile(t, "model-0-1")

	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)
	completed := harness.capture(t, name)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, completed.Status.Phase, completed.Status.Conditions)
	factors := completed.Status.Artifact.Identity.Factors
	require.Equal(t, "2", factors[cacheidentity.GroupSizeFactor])
	require.Equal(t, "1", factors[cacheidentity.GroupWorkerIndexFactor])
	require.Equal(t, testLeaderRuntimeHash, factors[cacheidentity.GroupLeaderRuntimeHashFactor])
	require.Equal(t, workload.KindLeaderWorkerSet, factors[cacheidentity.WorkloadKindFactor])
}

// The captures of a LeaderWorkerSet that is gone or going are left for the garbage collector.
func TestCaptureReconcilerLeavesTheCapturesOfADeletedLeaderWorkerSet(t *testing.T) {
	for name, finalizers := range map[string][]string{"deleted": nil, "being deleted": {"example.com/hold"}} {
		t.Run(name, func(t *testing.T) {
			harness := newGroupHarness(t)
			t4 := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
			harness.addPod(t, harness.groupPod(t, 0, readyStatus(t4)))
			harness.reconcile(t, "model-0")
			capture := "model-kcc-" + lwsTestRevision + "-w0-tesla-t4"
			harness.endCapture(t, "model-0", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"registry.example/team/kernel-cache-model@sha256:` + strings.Repeat("c", 64) + `"}`})
			harness.reconcile(t, "model-0")
			if finalizers != nil {
				harness.leaderWorkerSet.SetFinalizers(finalizers)
				require.NoError(t, harness.Update(t.Context(), harness.leaderWorkerSet))
			}
			require.NoError(t, harness.Delete(t.Context(), harness.leaderWorkerSet))
			before := harness.capture(t, capture).Status

			reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
			require.NoError(t, err)
			require.Equal(t, before, harness.capture(t, capture).Status)
		})
	}
}

// A capture completes only from a Pod at its own place in its group, of its revision.
func TestGeneratedCaptureFitsPod(t *testing.T) {
	leaderWorkerSet := optedInLeaderWorkerSet("model", "team")
	owner := *metav1.NewControllerRef(leaderWorkerSet, workload.LeaderWorkerSetGVK)
	owner.BlockOwnerDeletion = ptr.To(false)
	resolved := func() *workload.Workload {
		return &workload.Workload{
			Kind: workload.KindLeaderWorkerSet, Name: "model", UID: leaderWorkerSet.GetUID(), RevisionID: lwsTestRevision,
			CaptureOwner: owner, Group: &workload.Group{Size: 2, WorkerIndex: 1},
		}
	}
	capture := func() *v1alpha1.KernelCacheCapture {
		return &v1alpha1.KernelCacheCapture{
			ObjectMeta: metav1.ObjectMeta{Name: "model-kcc-" + lwsTestRevision + "-w1-tesla-t4", OwnerReferences: []metav1.OwnerReference{owner}},
			Spec: v1alpha1.KernelCacheCaptureSpec{
				SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindLeaderWorkerSet, Name: "model"},
				GPUModel:  teslaT4,
				Group:     &v1alpha1.KernelCacheCaptureGroup{Size: 2, WorkerIndex: 1},
			},
		}
	}
	require.NoError(t, generatedCaptureFitsPod(capture(), resolved()))

	for name, change := range map[string]func(*v1alpha1.KernelCacheCapture, *workload.Workload){
		"a Deployment":            func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.Kind = workload.KindDeployment },
		"another workload":        func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.Name = "other" },
		"another owner":           func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.CaptureOwner.UID = "other" },
		"the leader":              func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.Group.WorkerIndex = 0 },
		"a group of another size": func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.Group.Size = 3 },
		"no group":                func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.Group = nil },
		"another revision":        func(_ *v1alpha1.KernelCacheCapture, w *workload.Workload) { w.RevisionID = "other" },
		"another GPU model":       func(c *v1alpha1.KernelCacheCapture, _ *workload.Workload) { c.Spec.GPUModel = nvidiaL4 },
	} {
		t.Run(name, func(t *testing.T) {
			c, w := capture(), resolved()
			change(c, w)
			require.Error(t, generatedCaptureFitsPod(c, w))
		})
	}
}

// The webhook's hash of the leader's runtime is a factor of the cache, and is checked as the
// others are.
func TestParseRuntimeInfoChecksTheLeaderRuntimeHash(t *testing.T) {
	info := map[string]string{runtimeInfoModelURIHashKey: sha("model"), runtimeInfoLeaderRuntimeHashKey: testLeaderRuntimeHash}
	encoded, err := json.Marshal(info)
	require.NoError(t, err)
	parsed, err := parseRuntimeInfo(map[string]string{runtimeResultRuntimeInfoKey: string(encoded)})
	require.NoError(t, err)
	require.Equal(t, testLeaderRuntimeHash, parsed[runtimeInfoLeaderRuntimeHashKey])

	info[runtimeInfoLeaderRuntimeHashKey] = "not a hash"
	encoded, err = json.Marshal(info)
	require.NoError(t, err)
	_, err = parseRuntimeInfo(map[string]string{runtimeResultRuntimeInfoKey: string(encoded)})
	require.Error(t, err)
}

// A worker that loaded a cache is checked once its leader is ready, after the group compiled.
func TestCheckOfAWorkerWaitsForItsLeader(t *testing.T) {
	leaderWorkerSet := optedInLeaderWorkerSet("model", "team")
	leaderSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "model", UID: "leader-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leaderWorkerSet, workload.LeaderWorkerSetGVK)},
	}}
	workerSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "model-0", UID: "worker-set-uid",
		OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "model-0", UID: "model-0-uid", Controller: ptr.To(true)}},
	}}
	leader := checkedPod(t, "model-0", runningStatus(loadedT4()))
	leader.Labels[workload.LeaderWorkerSetNameLabel] = "model"
	leader.Labels[workload.LeaderWorkerSetRevisionLabel] = lwsTestRevision
	leader.Labels[leaderWorkerIndexLabel] = "0"
	leader.Annotations["leaderworkerset.sigs.k8s.io/size"] = "2"
	leader.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "model", UID: "leader-set-uid", Controller: ptr.To(true)}}
	require.NoError(t, workload.RecordGroup(leader, &workload.GroupRecord{Size: 2, LeaderRuntimeHash: testLeaderRuntimeHash}))
	worker := checkedPod(t, "model-0-1", runningStatus(loadedT4()))
	worker.Labels[workload.LeaderWorkerSetNameLabel] = "model"
	worker.Labels[workload.LeaderWorkerSetRevisionLabel] = lwsTestRevision
	worker.Labels[appsv1.PodIndexLabel] = "1"
	worker.Annotations["leaderworkerset.sigs.k8s.io/size"] = "2"
	worker.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "model-0", UID: "worker-set-uid", Controller: ptr.To(true)}}
	require.NoError(t, workload.RecordGroup(worker, &workload.GroupRecord{Size: 2, WorkerIndex: 1, LeaderRuntimeHash: testLeaderRuntimeHash}))

	k8sClient := checkClient(t, nil, leaderWorkerSet, leaderSet, workerSet, leader, worker, enabledConfig())
	reconciler := &KernelCacheCheckReconciler{Client: k8sClient, Reader: k8sClient}
	result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(worker)})
	require.NoError(t, err)
	require.Equal(t, captureCheckInterval, result.RequeueAfter)
	checked := &corev1.Pod{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(worker), checked))
	require.Empty(t, checked.Spec.EphemeralContainers)

	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(leader), leader))
	leader.Status = readyStatus(loadedT4())
	require.NoError(t, k8sClient.Status().Update(t.Context(), leader))
	result, err = reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(worker)})
	require.NoError(t, err)
	require.Zero(t, result)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(worker), checked))
	require.Len(t, checked.Spec.EphemeralContainers, 1)

	// The leader is checked as a Pod of a Deployment is.
	result, err = reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(leader)})
	require.NoError(t, err)
	require.Zero(t, result)
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(leader), checked))
	require.Len(t, checked.Spec.EphemeralContainers, 1)

	// A worker whose group cannot be read is tried again.
	failing := interceptor.NewClient(k8sClient.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*appsv1.StatefulSet); ok {
			return errors.New("timeout")
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	unchecked := worker.DeepCopy()
	unchecked.Name, unchecked.ResourceVersion = "model-0-2", ""
	unchecked.Labels[appsv1.PodIndexLabel] = "2"
	require.NoError(t, k8sClient.Create(t.Context(), unchecked))
	_, err = (&KernelCacheCheckReconciler{Client: failing, Reader: failing}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(unchecked)})
	require.ErrorContains(t, err, "timeout")
}
