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
package blocked

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const cacheImage = "registry.example:5000/team/vllm@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

var now = time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

// podWithCache is a Pod on a node, with one cache of the webhook and an image volume of its own.
func podWithCache(linker *corev1.ContainerState, runtime *corev1.ContainerState) *corev1.Pod {
	pod := &corev1.Pod{Spec: corev1.PodSpec{
		NodeName: "node-a",
		InitContainers: []corev1.Container{
			{Name: "download"},
			{Name: gpumodel.LinkerContainerName, VolumeMounts: []corev1.VolumeMount{{Name: "kernel-cache-source-0"}, {Name: "kernel-cache-runtime-0"}}},
		},
		Containers: []corev1.Container{{Name: "vllm", VolumeMounts: []corev1.VolumeMount{{Name: "kernel-cache-source-0"}}}, {Name: "proxy"}},
		Volumes: []corev1.Volume{
			{Name: "model", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: "registry.example/model:v1"}}},
			{Name: "kernel-cache-source-0", VolumeSource: corev1.VolumeSource{Image: &corev1.ImageVolumeSource{Reference: cacheImage}}},
			{Name: "kernel-cache-runtime-0", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}}
	if linker != nil {
		pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "download"}, {Name: gpumodel.LinkerContainerName, State: *linker}}
	}
	if runtime != nil {
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm", State: *runtime}}
	}
	return pod
}

func waiting(reason, message string) *corev1.ContainerState {
	return &corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
}

func TestReason(t *testing.T) {
	done := &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	running := func(since time.Duration) *corev1.ContainerState {
		return &corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: metav1.NewTime(now.Add(-since))}}
	}
	deleted := func(pod *corev1.Pod) *corev1.Pod {
		pod.DeletionTimestamp = &metav1.Time{Time: now}
		return pod
	}
	for name, test := range map[string]struct {
		pod  *corev1.Pod
		want string
	}{
		"nothing is known yet":                 {pod: podWithCache(nil, nil)},
		"the linker waits for its turn":        {pod: podWithCache(waiting("PodInitializing", ""), waiting("PodInitializing", ""))},
		"the linker is created":                {pod: podWithCache(waiting("ContainerCreating", ""), nil)},
		"no reason":                            {pod: podWithCache(waiting("", ""), nil)},
		"the image of a cache is gone":         {pod: podWithCache(waiting("ImagePullBackOff", "Back-off pulling image \""+cacheImage+"\": not found"), nil), want: "ImagePullBackOff: Back-off pulling image \"" + cacheImage},
		"a reason of one container runtime":    {pod: podWithCache(waiting("SignatureValidationFailed", ""), nil), want: "the init container kernel-cache-linker does not start: SignatureValidationFailed"},
		"the linker crashes":                   {pod: podWithCache(waiting("CrashLoopBackOff", "back-off 10s"), nil), want: "CrashLoopBackOff"},
		"the linker was killed":                {pod: podWithCache(&corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}}, nil), want: "OOMKilled: exit code 137"},
		"the linker was stopped with its Pod":  {pod: deleted(podWithCache(&corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 143, Reason: "Error"}}, nil))},
		"a deleted Pod had no image":           {pod: deleted(podWithCache(waiting("ImagePullBackOff", "Back-off pulling image \""+cacheImage+"\": not found"), nil)), want: "ImagePullBackOff"},
		"the linker of a deleted Pod hung":     {pod: deleted(podWithCache(running(10*time.Minute), nil)), want: "runs for more than 10m0s"},
		"the linker works":                     {pod: podWithCache(running(time.Minute), nil)},
		"the linker hangs":                     {pod: podWithCache(running(10*time.Minute), nil), want: "runs for more than 10m0s"},
		"the runtime starts":                   {pod: podWithCache(done, waiting("ContainerCreating", ""))},
		"the runtime has its own problem":      {pod: podWithCache(done, waiting("ImagePullBackOff", "Back-off pulling image \"registry.example/vllm:v1\""))},
		"the runtime's own image volume":       {pod: podWithCache(done, waiting("ImagePullBackOff", "Back-off pulling image \"registry.example/model:v1\""))},
		"the runtime crashes":                  {pod: podWithCache(done, waiting("CrashLoopBackOff", "back-off 5m0s restarting failed container=vllm"))},
		"the runtime restarts without a cache": {pod: podWithCache(done, waiting("ErrImagePull", "failed to pull and unpack image \""+cacheImage+"\": not found")), want: "the container vllm does not start: ErrImagePull"},
		"a Pod without the linker": {pod: &corev1.Pod{Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{Name: "download", State: *waiting("ErrImagePull", cacheImage)}},
			ContainerStatuses:     []corev1.ContainerStatus{{Name: "vllm", State: *waiting("ErrImagePull", cacheImage)}},
		}}},
	} {
		t.Run(name, func(t *testing.T) {
			got := Reason(test.pod, now)
			if test.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, test.want)
		})
	}

	long := Reason(podWithCache(waiting("ErrImagePull", strings.Repeat("é", 2000)), nil), now)
	require.Less(t, len(long), 500, "the note of an event holds 1024 bytes")
	require.True(t, strings.HasSuffix(long, "é..."), long)
}

// A runtime that crashes with the kernel cache before it serves would do so for good. A runtime that
// served for a while has another problem.
func TestCrashReason(t *testing.T) {
	const loaded = `{"identified": true, "kernelCache": "team/cache"}`
	at := func(minute int) metav1.Time { return metav1.NewTime(now.Add(time.Duration(minute) * time.Minute)) }
	crashing := func(name string, restarts int32, ran time.Duration) corev1.ContainerStatus {
		return corev1.ContainerStatus{Name: name, RestartCount: restarts, State: *waiting("CrashLoopBackOff", "back-off 40s"), LastTerminationState: corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{ExitCode: 132, StartedAt: at(100), FinishedAt: metav1.NewTime(at(100).Add(ran))},
		}}
	}
	for name, test := range map[string]struct {
		decision string
		runtime  corev1.ContainerStatus
		// ready is the minute of the last change of the Ready condition.
		ready int
		want  string
	}{
		"it crashes at each start":     {decision: loaded, runtime: crashing("vllm", 3, time.Minute), want: "the container vllm crashed 4 times with KernelCache team/cache, the last time with exit code 132"},
		"it loads a large model first": {decision: loaded, runtime: crashing("vllm", 3, time.Hour), want: "crashed 4 times"},
		"it is ready until it crashes": {decision: loaded, runtime: crashing("vllm", 3, time.Minute), ready: 20, want: "crashed 4 times"},
		"it served for long":           {decision: loaded, runtime: crashing("vllm", 3, time.Hour), ready: 20},
		"it may still come up":         {decision: loaded, runtime: crashing("vllm", 2, time.Minute)},
		"it runs again":                {decision: loaded, runtime: corev1.ContainerStatus{Name: "vllm", RestartCount: 5, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}},
		"another container crashes":    {decision: loaded, runtime: crashing("proxy", 9, time.Minute)},
		"it loaded no cache":           {decision: `{"identified": true, "message": "no cache for this GPU"}`, runtime: crashing("vllm", 3, time.Minute), want: "crashed 4 times with the cache folder that the kernel cache gave it"},
		"an earlier linker":            {runtime: crashing("vllm", 3, time.Minute), want: "crashed 4 times with the cache folder"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := podWithCache(&corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: test.decision, FinishedAt: at(1)}}, nil)
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{test.runtime}
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse, LastTransitionTime: at(test.ready)}}
			require.Empty(t, Reason(pod, now))
			got := CrashReason(pod)
			if test.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, test.want)
		})
	}
}

// The webhook gives a Pod without a cache a folder to capture from, which outlives its containers. A
// file that the runtime left half written there makes it crash at each start.
func TestCrashReasonOfAPodThatCaptures(t *testing.T) {
	plan, err := captureconfig.MarshalPlan(captureconfig.Plan{
		Version:     captureconfig.PlanVersion,
		TargetImage: "registry.example/team/vllm:v1",
		CachePaths:  []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"}},
		Volumes:     []captureconfig.Volume{{Name: "kernel-cache-runtime-0"}},
		RuntimeInfo: captureconfig.RuntimeInfo{RuntimeImage: "vllm/vllm-openai:v0.35.0"},
	})
	require.NoError(t, err)
	for name, test := range map[string]struct {
		linker    corev1.ContainerState
		container string
		plan      string
		want      string
	}{
		"the runtime":              {container: "vllm", plan: plan, want: "the container vllm crashed 4 times with the cache folder that the kernel cache gave it"},
		"another container":        {container: "proxy", plan: plan},
		"a Pod that captures none": {container: "vllm"},
		"a plan that nobody reads": {container: "vllm", plan: "{"},
		"its linker has not ended": {container: "vllm", plan: plan, linker: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
	} {
		t.Run(name, func(t *testing.T) {
			state := test.linker
			if state.Running == nil {
				state.Terminated = &corev1.ContainerStateTerminated{Message: `{"identified": true}`}
			}
			pod := podWithCache(&state, nil)
			pod.Spec.Volumes = pod.Spec.Volumes[2:]
			pod.Spec.InitContainers[1].VolumeMounts = nil
			pod.Spec.InitContainers[1].Env = []corev1.EnvVar{{Name: captureconfig.PlanEnv, Value: test.plan}}
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: test.container, RestartCount: 3, State: *waiting("CrashLoopBackOff", "")}}
			got := CrashReason(pod)
			if test.want == "" {
				require.Empty(t, got)
				return
			}
			require.Equal(t, test.want, got)
		})
	}
}

func TestWaitsForLinkerAndStarted(t *testing.T) {
	done := &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
	running := &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	unscheduled := podWithCache(nil, nil)
	unscheduled.Spec.NodeName = ""
	plain := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "node-a"}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{State: *running}}}}
	for name, test := range map[string]struct {
		pod            *corev1.Pod
		waits, started bool
	}{
		"no status yet":          {pod: podWithCache(nil, nil), waits: true},
		"the linker waits":       {pod: podWithCache(waiting("PodInitializing", ""), waiting("PodInitializing", "")), waits: true},
		"the linker runs":        {pod: podWithCache(running, waiting("PodInitializing", ""))},
		"the linker failed":      {pod: podWithCache(&corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}, running)},
		"the runtime waits":      {pod: podWithCache(done, waiting("ContainerCreating", ""))},
		"the runtime is unknown": {pod: podWithCache(done, nil)},
		"the runtime runs":       {pod: podWithCache(done, running), started: true},
		"no node yet":            {pod: unscheduled},
		"no linker":              {pod: plain, started: true},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, test.waits, WaitsForLinker(test.pod))
			require.Equal(t, test.started, Started(test.pod))
		})
	}
}

func TestNodeProblem(t *testing.T) {
	updated := func(since time.Duration) metav1.Time { return metav1.NewTime(now.Add(-since)) }
	for name, test := range map[string]struct {
		info v1alpha1.KernelCacheNodeCacheInfo
		want string
	}{
		"ready":                      {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStateReady, LastUpdate: updated(time.Hour)}},
		"failed":                     {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStateError, Message: "ErrImagePull: x509"}, want: "ErrImagePull: x509"},
		"failed without a message":   {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStateError}, want: "its preparation failed"},
		"pulling":                    {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStatePulling, LastUpdate: updated(9 * time.Minute)}},
		"pulling for too long":       {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStatePulling, LastUpdate: updated(10 * time.Minute)}, want: "after 10m0s"},
		"pending for too long":       {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStatePending, LastUpdate: updated(time.Hour)}, want: "after 10m0s"},
		"pending at an unknown time": {info: v1alpha1.KernelCacheNodeCacheInfo{State: v1alpha1.KernelCacheNodePreparationStatePending}},
	} {
		t.Run(name, func(t *testing.T) {
			got := NodeProblem(test.info, now)
			if test.want == "" {
				require.Empty(t, got)
				return
			}
			require.Contains(t, got, test.want)
		})
	}
}
