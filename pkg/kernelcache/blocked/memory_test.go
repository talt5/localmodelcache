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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

func TestMemoryHoldsARevisionForAWhile(t *testing.T) {
	memory := NewMemory()
	clock := now
	memory.now = func() time.Time { return clock }

	memory.Hold("team/a/1", "no image")
	memory.Hold("team/b/1", "no image")
	reason, held := memory.Held("team/a/1")
	require.True(t, held)
	require.Equal(t, "no image", reason)
	_, held = memory.Held("team/a/2")
	require.False(t, held, "another revision may work")

	memory.Release("team/b/1")
	_, held = memory.Held("team/b/1")
	require.False(t, held)

	clock = clock.Add(Pause - time.Second)
	_, held = memory.Held("team/a/1")
	require.True(t, held)
	clock = clock.Add(time.Second)
	_, held = memory.Held("team/a/1")
	require.False(t, held, "the kernel cache is tried again")

	memory.Hold("team/c/1", "no image")
	require.Len(t, memory.held, 1, "what is over is forgotten")
}

func TestMemoryKnowsWhichPodsWereNotCreated(t *testing.T) {
	memory := NewMemory()
	clock := now
	memory.now = func() time.Time { return clock }
	first, second := types.NamespacedName{Namespace: "team", Name: "qwen-0"}, types.NamespacedName{Namespace: "team", Name: "qwen-1"}

	require.False(t, memory.NotCreated(first))
	memory.Admitted(first)
	memory.Admitted(second)
	require.True(t, memory.NotCreated(first))
	memory.Created(second)
	require.False(t, memory.NotCreated(second))

	clock = clock.Add(Pause)
	require.False(t, memory.NotCreated(first))
	memory.Admitted(second)
	require.Len(t, memory.admitted, 1)
}

// The webhook and the controllers work without a memory, as in tests and tools.
func TestNilMemory(t *testing.T) {
	var memory *Memory
	name := types.NamespacedName{Name: "pod"}
	memory.Hold("key", "reason")
	memory.Release("key")
	memory.Admitted(name)
	memory.Created(name)
	_, held := memory.Held("key")
	require.False(t, held)
	require.False(t, memory.NotCreated(name))
}

// The webhook asks with the workload that it resolved, and the controller remembers with the Pod
// that the webhook recorded it on: both must mean the same Pods.
func TestKeyOfMatchesTheKeyOfTheWebhook(t *testing.T) {
	deployment := &workload.Workload{Kind: workload.KindDeployment, Name: "vllm", RevisionID: "669889f77f"}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Labels: map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "669889f77f"}}}
	workload.Record(pod, deployment.Name)
	require.Equal(t, Key("team", deployment.Name, deployment.CaptureID()), KeyOf(pod))

	worker := &workload.Workload{Kind: workload.KindLeaderWorkerSet, Name: "qwen", RevisionID: "5d8c7f9b6", Group: &workload.Group{Size: 2, WorkerIndex: 1}}
	pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Labels: map[string]string{workload.LeaderWorkerSetRevisionLabel: "5d8c7f9b6"}}}
	workload.Record(pod, worker.Name)
	require.NoError(t, workload.RecordGroup(pod, &workload.GroupRecord{Size: 2, WorkerIndex: 1, LeaderRuntimeHash: "sha256:1"}))
	require.Equal(t, Key("team", worker.Name, worker.CaptureID()), KeyOf(pod))
	require.NotContains(t, KeyOf(pod), "team/qwen/5d8c7f9b6-w0")
}
