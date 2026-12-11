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

package localmodelnode

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

// recordedEvent is an event that eventCapture received.
type recordedEvent struct {
	regarding, related        runtime.Object
	eventType, reason, action string
	note                      string
}

// eventCapture is an events.EventRecorder that keeps what it is given.
type eventCapture struct{ events []recordedEvent }

func (e *eventCapture) Eventf(regarding, related runtime.Object, eventType, reason, action, note string, args ...any) {
	e.events = append(e.events, recordedEvent{
		regarding: regarding, related: related, eventType: eventType, reason: reason, action: action, note: fmt.Sprintf(note, args...),
	})
}

// take returns the events received since the last call.
func (e *eventCapture) take() []recordedEvent {
	events := e.events
	e.events = nil
	return events
}

func TestFailureOf(t *testing.T) {
	job := func(name string, minute int, status batchv1.JobStatus) batchv1.Job {
		return batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: "localmodelcache-jobs",
				CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)),
			},
			Status: status,
		}
	}
	failedWith := func(reason, message string) batchv1.JobStatus {
		return batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailureTarget, Status: corev1.ConditionTrue, Reason: "Ignored"},
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: reason, Message: message},
		}}
	}
	succeeded := batchv1.JobStatus{Succeeded: 1}

	tests := map[string]struct {
		jobs    []batchv1.Job
		wantJob string
		want    []string
	}{
		"no Job": {},
		"a Job that runs and has not failed": {
			jobs: []batchv1.Job{job("running", 1, batchv1.JobStatus{Active: 1})},
		},
		"a Job that retries a failed Pod": {
			jobs:    []batchv1.Job{job("old", 1, failedWith("BackoffLimitExceeded", "")), job("retrying", 2, batchv1.JobStatus{Active: 1, Failed: 1})},
			wantJob: "retrying",
			want:    []string{"a Pod of its Job retrying failed, and the Job retries", "log in namespace localmodelcache-jobs"},
		},
		"the newest Job failed for good": {
			jobs: []batchv1.Job{
				job("older", 1, failedWith("DeadlineExceeded", "")),
				job("newest", 3, failedWith("BackoffLimitExceeded", "Job has reached the specified backoff limit")),
				job("middle", 2, failedWith("DeadlineExceeded", "")),
			},
			wantJob: "newest",
			want: []string{
				"its Job newest failed (BackoffLimitExceeded: Job has reached the specified backoff limit)",
				"Read its log in namespace localmodelcache-jobs, fix the cause and delete the Job",
			},
		},
		"a failed Job without a reason": {
			jobs:    []batchv1.Job{job("bare", 1, batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}})},
			wantJob: "bare",
			want:    []string{"its Job bare failed. Read its log"},
		},
		"downloads that succeeded without a folder, as often as allowed": {
			jobs:    []batchv1.Job{job("first", 1, succeeded), job("second", 2, succeeded)},
			wantJob: "second",
			want:    []string{"its Jobs succeeded, but the model's folder did not appear", "node agent's hostPath"},
		},
		"a download that succeeded once, and repeats": {
			jobs: []batchv1.Job{job("first", 1, succeeded)},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			failure := failureOf(tc.jobs)
			if tc.want == nil {
				require.Nil(t, failure)
				return
			}
			require.NotNil(t, failure)
			require.NotNil(t, failure.job)
			require.Equal(t, tc.wantJob, failure.job.Name)
			for _, part := range tc.want {
				require.Contains(t, failure.cause, part)
			}
			require.NotContains(t, failure.cause, "Ignored", "only the Failed condition tells why")
		})
	}
}

func TestWarnWaitingPods(t *testing.T) {
	const uri = "hf://Qwen/Qwen3-8B"
	key := v1alpha1.GetStorageKey(uri, nil)
	otherKey := v1alpha1.GetStorageKey("hf://org/other", nil)
	localModelNode := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
		Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "qwen3", SourceModelUri: uri},
			{ModelName: "qwen3", Namespace: "team", SourceModelUri: uri},
			{ModelName: "other", SourceModelUri: "hf://org/other"},
		}},
	}
	pod := func(name string) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)}}
	}
	vllm, second, unrelated := pod("vllm"), pod("second"), pod("unrelated")
	failedJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: "qwen3-worker-1-abcde", Namespace: "localmodelcache-jobs"}}
	failure := downloadFailure{job: failedJob, cause: "its Job qwen3-worker-1-abcde failed"}

	recorder := &eventCapture{}
	reconciler := &LocalModelNodeReconciler{Recorder: recorder}
	waiting := map[string][]*corev1.Pod{key: {vllm, second}, otherKey: {unrelated}}
	reconciler.warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: failure})

	events := recorder.take()
	require.Len(t, events, 2, "each Pod that waits for the folder, and none that waits for a model that is downloading")
	require.ElementsMatch(t, []runtime.Object{vllm, second}, []runtime.Object{events[0].regarding, events[1].regarding})
	for _, event := range events {
		require.Equal(t, corev1.EventTypeWarning, event.eventType)
		require.Equal(t, ModelDownloadErrorReason, event.reason)
		require.Equal(t, "Download", event.action)
		require.Same(t, failedJob, event.related, "the failed Job is the related object")
		require.Equal(t, "Waits for the models qwen3, team/qwen3 (hf://Qwen/Qwen3-8B), whose download to node worker-1 failed: "+
			"its Job qwen3-worker-1-abcde failed.", event.note)
	}

	reconciler.warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: failure})
	require.Empty(t, recorder.take(), "a Pod is told once about a cause")

	third := pod("third")
	waiting[key] = append(waiting[key], third)
	reconciler.warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: failure})
	events = recorder.take()
	require.Len(t, events, 1, "a Pod that starts to wait is told")
	require.Same(t, third, events[0].regarding)

	retried := downloadFailure{cause: "the node agent cannot start its download Job: denied"}
	reconciler.warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: retried})
	events = recorder.take()
	require.Len(t, events, 3, "every Pod is told about a new cause")
	require.True(t, events[0].related == nil, "without a Job there is no related object, not a nil Job, which the recorder cannot refer to")

	reconciler.warnWaitingPods(localModelNode, waiting, nil)
	require.Empty(t, recorder.take())
	reconciler.warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: retried})
	require.Len(t, recorder.take(), 3, "a download that failed again, after it no longer did, is told again")

	(&LocalModelNodeReconciler{}).warnWaitingPods(localModelNode, waiting, map[string]downloadFailure{key: failure})
}

func TestWaitingNote(t *testing.T) {
	one := []v1alpha1.LocalModelInfo{{ModelName: "qwen3", Namespace: "team", SourceModelUri: "hf://Qwen/Qwen3-8B"}}
	require.Equal(t, "Waits for the model team/qwen3 (hf://Qwen/Qwen3-8B), whose download to node worker-1 failed: it failed.",
		waitingNote(one, "worker-1", downloadFailure{cause: "it failed"}))

	long := waitingNote(one, "worker-1", downloadFailure{cause: strings.Repeat("é", maxEventNote)})
	require.LessOrEqual(t, len(long), maxEventNote, "the API server refuses a longer note")
	require.True(t, utf8.ValidString(long))
	require.True(t, strings.HasSuffix(long, "..."))
}

func TestTruncateNote(t *testing.T) {
	require.Equal(t, "short", truncateNote("short", 10))
	require.Equal(t, "exactly 10", truncateNote("exactly 10", 10))
	require.Equal(t, "eleven ...", truncateNote("eleven char", 10))
	require.Equal(t, "ab...", truncateNote("abéééé", 6), "a character is not cut in two")
}
