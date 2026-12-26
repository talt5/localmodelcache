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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

// checkedPod is a Pod that mounts a cache for a T4 and one for an L4, as the webhook prepares it.
func checkedPod(t *testing.T, name string, status corev1.PodStatus) *corev1.Pod {
	t.Helper()
	linker := corev1.Container{Name: gpumodel.LinkerContainerName}
	for index, cache := range []string{"t4", "l4"} {
		require.NoError(t, captureconfig.AddCheckCache(&linker, captureconfig.CheckCache{
			KernelCache: "team/" + cache, Volume: fmt.Sprintf("kernel-cache-source-%d", index), Path: "io.vllm.cache",
			ContainerName: "vllm", CacheVolume: captureconfig.Volume{Name: "kernel-cache-runtime-0"},
		}))
	}
	volumes := make([]corev1.Volume, 0, 3)
	volumes = append(volumes, corev1.Volume{Name: "kernel-cache-runtime-0", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
	for index := range 2 {
		volumes = append(volumes, corev1.Volume{
			Name:         fmt.Sprintf("kernel-cache-source-%d", index),
			VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: fmt.Sprintf("registry.example/team/cache@sha256:%064d", index)}},
		})
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "team", UID: types.UID(name + "-uid"),
			Labels:      map[string]string{constants.KernelCacheWorkloadLabelKey: "model"},
			Annotations: map[string]string{constants.KernelCacheUsageAnnotationKey: "team/t4,team/l4"},
		},
		Spec: corev1.PodSpec{
			NodeName:       "node-a",
			InitContainers: []corev1.Container{linker},
			Containers:     []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai:v0.35.0"}},
			Volumes:        volumes,
		},
		Status: status,
	}
}

func loadedT4() gpumodel.Decision {
	return gpumodel.Decision{GPUModel: teslaT4, Identified: true, KernelCache: "team/t4"}
}

// checkClient is a fake client that applies an update of the ephemeralcontainers subresource, as
// the API server does, or refuses it.
func checkClient(t *testing.T, refuse error, objects ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.KernelCache{}, &corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResource != "ephemeralcontainers" {
				return c.SubResource(subResource).Update(ctx, obj, opts...)
			}
			if refuse != nil {
				return refuse
			}
			return c.Update(ctx, obj)
		}}).Build()
}

func enabledConfig() *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data:       map[string]string{"kernelcache": `{"enabled":true,"mcvImage":"example/mcv:test"}`},
	}
}

func TestCheckContainerStartsOnceTheRuntimeIsReady(t *testing.T) {
	notReady := readyStatus(loadedT4())
	notReady.ContainerStatuses[0].Ready = false
	withoutSettings := checkedPod(t, "without-settings", readyStatus(loadedT4()))
	withoutSettings.Spec.InitContainers[0].Env = nil
	checked := checkedPod(t, "checked", readyStatus(loadedT4()))
	checked.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "kernel-cache-check", Image: "earlier"}}}

	for _, tc := range []struct {
		name   string
		pod    *corev1.Pod
		config string
		source string
	}{
		{name: "loaded the cache of the T4", pod: checkedPod(t, "t4", readyStatus(loadedT4())), source: "kernel-cache-source-0"},
		{
			name:   "loaded the cache of the L4",
			pod:    checkedPod(t, "l4", readyStatus(gpumodel.Decision{GPUModel: nvidiaL4, Identified: true, KernelCache: "team/l4"})),
			source: "kernel-cache-source-1",
		},
		{name: "the runtime is not ready", pod: checkedPod(t, "not-ready", notReady)},
		{name: "loaded no cache", pod: checkedPod(t, "none", readyStatus(gpumodel.Decision{GPUModel: nvidiaL4, Identified: true, Message: "none"}))},
		{name: "has no check settings", pod: withoutSettings},
		{name: "was checked", pod: checked},
		{name: "the kernel cache is off", pod: checkedPod(t, "off", readyStatus(loadedT4())), config: `{"enabled":false,"mcvImage":"example/mcv:test"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := enabledConfig()
			if tc.config != "" {
				config.Data["kernelcache"] = tc.config
			}
			k8sClient := checkClient(t, nil, tc.pod, config)
			reconciler := &KernelCacheCheckReconciler{Client: k8sClient, Reader: k8sClient}
			for range 2 {
				result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(tc.pod)})
				require.NoError(t, err)
				require.Zero(t, result)
			}

			pod := &corev1.Pod{}
			require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(tc.pod), pod))
			if tc.source == "" {
				require.Equal(t, tc.pod.Spec.EphemeralContainers, pod.Spec.EphemeralContainers)
				return
			}
			require.Len(t, pod.Spec.EphemeralContainers, 1, "a Pod is checked once")
			check := pod.Spec.EphemeralContainers[0]
			require.Equal(t, "kernel-cache-check", check.Name)
			require.Equal(t, "example/mcv:test", check.Image)
			env := map[string]string{}
			for _, variable := range check.Env {
				env[variable.Name] = variable.Value
			}
			require.Equal(t, "true", env[captureconfig.CheckModeEnv])
			var checkConfig captureconfig.CheckConfig
			require.NoError(t, json.Unmarshal([]byte(env[captureconfig.CheckConfigEnv]), &checkConfig))
			require.Equal(t, captureconfig.CheckConfig{Version: 1, CacheDir: "/workspace/cache", SourceDir: "/workspace/source/io.vllm.cache"}, checkConfig)
			require.Equal(t, []corev1.VolumeMount{
				{Name: "kernel-cache-runtime-0", MountPath: "/workspace/cache", ReadOnly: true},
				{Name: tc.source, MountPath: "/workspace/source", ReadOnly: true},
			}, check.VolumeMounts, "the check reads the runtime's folder and the cache that the linker loaded")
			require.Empty(t, check.Resources)
			require.Equal(t, int64(0), *check.SecurityContext.RunAsUser, "the runtime runs as the root user of its image")
		})
	}
}

// A platform that refuses ephemeral containers gets no check, and the Pod runs as before.
func TestRefusedCheckIsNotTriedAgain(t *testing.T) {
	pod := checkedPod(t, "refused", readyStatus(loadedT4()))
	k8sClient := checkClient(t, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, pod.Name, errors.New("denied by policy")), pod, enabledConfig())
	result, err := (&KernelCacheCheckReconciler{Client: k8sClient, Reader: k8sClient}).Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
	require.NoError(t, err)
	require.Zero(t, result)
}

// checkStatus is the status of a Pod whose check container ended with a result.
func checkStatus(decision gpumodel.Decision, result string, finishedAt time.Time) corev1.PodStatus {
	status := readyStatus(decision)
	status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
		Name:  "kernel-cache-check",
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: result, FinishedAt: metav1.NewTime(finishedAt)}},
	}}
	return status
}

const ignoredResult = `{"state":"Ignored","message":"the runtime compiled again: torch_compile_cache/5d1c0b9e2a"}`

func TestPodsThatIgnoredTheCacheAreRecorded(t *testing.T) {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	pods := []corev1.Pod{
		*checkedPod(t, "ignored", checkStatus(loadedT4(), ignoredResult, at)),
		*checkedPod(t, "used", checkStatus(loadedT4(), `{"state":"Used"}`, at)),
		*checkedPod(t, "failed", checkStatus(loadedT4(), `{"state":"Failed","message":"cannot read"}`, at)),
		*checkedPod(t, "unreadable", checkStatus(loadedT4(), "exec format error", at)),
		*checkedPod(t, "running", readyStatus(loadedT4())),
		*checkedPod(t, "ignored-another", checkStatus(gpumodel.Decision{GPUModel: nvidiaL4, Identified: true, KernelCache: "team/l4"}, ignoredResult, at)),
	}
	earlier := v1alpha1.KernelCacheIgnoredBy{
		PodUID: "gone", PodRef: v1alpha1.NamespacedName{Namespace: "team", Name: "gone"}, NodeName: "node-b",
		ObservedAt: metav1.NewTime(at.Add(-time.Hour)), Message: "the runtime compiled again: torch_compile_cache/0000000000",
	}

	ignoredBy, added := buildKernelCacheIgnoredBy(pods, "team/t4", []v1alpha1.KernelCacheIgnoredBy{earlier})
	require.Equal(t, []v1alpha1.KernelCacheIgnoredBy{{
		PodUID: "ignored-uid", PodRef: v1alpha1.NamespacedName{Namespace: "team", Name: "ignored"}, NodeName: "node-a",
		ObservedAt: metav1.NewTime(at), Message: "the runtime compiled again: torch_compile_cache/5d1c0b9e2a",
	}, earlier}, ignoredBy, "the newest first, and those of Pods that are gone stay")
	require.Len(t, added, 1)
	require.Equal(t, "ignored", added[0].Name)

	again, added := buildKernelCacheIgnoredBy(pods, "team/t4", ignoredBy)
	require.Equal(t, ignoredBy, again)
	require.Empty(t, added, "a Pod is reported once")

	none, _ := buildKernelCacheIgnoredBy(pods[1:2], "team/t4", nil)
	require.Nil(t, none)
}

func TestIgnoredByKeepsTheNewestPods(t *testing.T) {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	pods := make([]corev1.Pod, 0, 12)
	for index := range 12 {
		pods = append(pods, *checkedPod(t, fmt.Sprintf("pod-%02d", index), checkStatus(loadedT4(), ignoredResult, at.Add(time.Duration(index)*time.Minute))))
	}
	ignoredBy, added := buildKernelCacheIgnoredBy(pods, "team/t4", nil)
	require.Len(t, ignoredBy, 10)
	require.Len(t, added, 10)
	require.Equal(t, "pod-11", ignoredBy[0].PodRef.Name)
	require.Equal(t, "pod-02", ignoredBy[9].PodRef.Name)

	again, added := buildKernelCacheIgnoredBy(pods, "team/t4", ignoredBy)
	require.Equal(t, ignoredBy, again)
	require.Empty(t, added, "the older Pods are not reported again when they do not fit")
}

func TestIgnoredCacheIsReportedOnTheCacheAndThePod(t *testing.T) {
	at := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	pod := checkedPod(t, "ignored", checkStatus(loadedT4(), ignoredResult, at))
	cache := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: "t4", Namespace: "team"}}
	k8sClient := checkClient(t, nil, pod, cache)
	recorder := &regardingRecorder{}
	reconciler := &KernelCacheReconciler{Client: k8sClient, Recorder: recorder}

	for range 2 {
		require.NoError(t, reconciler.reconcileKernelCacheUsage(t.Context(), cache))
	}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
	require.Len(t, cache.Status.IgnoredBy, 1)
	require.Equal(t, 1, cache.Status.Usage.TotalPodsUsing)
	require.Len(t, recorder.notes, 2, "one event on the cache and one on the Pod, once")
	for _, note := range recorder.notes {
		require.Contains(t, note, "Warning KernelCacheIgnored")
		require.Contains(t, note, "torch_compile_cache/5d1c0b9e2a")
		require.True(t, strings.HasSuffix(note, "To capture it again, delete the KernelCache"), note)
	}
	require.IsType(t, &v1alpha1.KernelCache{}, recorder.regarding[0])
	require.Contains(t, recorder.notes[0], "Pod team/ignored on node node-a")
	require.IsType(t, &corev1.Pod{}, recorder.regarding[1])
	require.Contains(t, recorder.notes[1], "KernelCache team/t4")
}

// regardingRecorder records what each event is about, which the fake recorder leaves out.
type regardingRecorder struct {
	events.FakeRecorder
	regarding []runtime.Object
	notes     []string
}

func (r *regardingRecorder) Eventf(regarding, _ runtime.Object, eventtype, reason, _, note string, args ...any) {
	r.regarding = append(r.regarding, regarding)
	r.notes = append(r.notes, eventtype+" "+reason+" "+fmt.Sprintf(note, args...))
}

// The owner of a Pod learns from an event that its runtime used the cache, and which kernels the
// cache has. A runtime that did not use it is the KernelCacheReconciler's to report.
func TestUsedCacheIsReportedOnThePod(t *testing.T) {
	for result, want := range map[string][]string{
		`{"state":"Used","message":"compiled files in the cache: tilelang 10; new compiled files: none"}`: {"Normal KernelCacheUsed The runtime started with KernelCache team/t4: compiled files in the cache: tilelang 10; new compiled files: none"},
		`{"state":"Failed","message":"cannot read"}`:                                                      {"Warning KernelCacheCheckFailed Nothing tells whether the runtime used KernelCache team/t4: cannot read"},
		ignoredResult:       nil,
		"exec format error": nil,
	} {
		t.Run(result, func(t *testing.T) {
			pod := checkedPod(t, "pod", checkStatus(loadedT4(), result, time.Now()))
			recorder := &regardingRecorder{}
			reconciler := &KernelCacheLinkerReconciler{Client: checkClient(t, nil, pod), Recorder: recorder}
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(pod)})
			require.NoError(t, err)
			require.Equal(t, want, recorder.notes)
		})
	}
}

func TestCheckFinishedWakesTheCache(t *testing.T) {
	running := checkedPod(t, "pod", readyStatus(loadedT4()))
	ended := checkedPod(t, "pod", checkStatus(loadedT4(), ignoredResult, time.Now()))
	require.True(t, consumerPodPredicate().Update(event.UpdateEvent{ObjectOld: running, ObjectNew: ended}))
	require.False(t, consumerPodPredicate().Update(event.UpdateEvent{ObjectOld: ended, ObjectNew: ended.DeepCopy()}))
	// The event on the Pod is recorded once.
	require.True(t, linkerOrCheckFinished(event.UpdateEvent{ObjectOld: running, ObjectNew: ended}))
	require.False(t, linkerOrCheckFinished(event.UpdateEvent{ObjectOld: ended, ObjectNew: ended.DeepCopy()}))
}
