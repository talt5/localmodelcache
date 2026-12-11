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
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

// stagingJob is a download Job of the node agent's own version, which writes to the staging folder
// of key, in the state of status.
func stagingJob(name, key string, status batchv1.JobStatus) batchv1.Job {
	return batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "localmodelcache-jobs", UID: types.UID("uid-" + name),
			Labels: map[string]string{nodeLabel: "worker", storageKeyLabel: key},
		},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
			VolumeMounts: []corev1.VolumeMount{{Name: constants.PvcSourceMountName, SubPath: stagingFolder + "/" + key}},
		}}}}},
		Status: status,
	}
}

func TestNextWatch(t *testing.T) {
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	const timeout = 15 * time.Minute
	job := stagingJob("download", "key", batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))})
	written := stagedProgress{entries: 3, allocated: 4096, newest: start}
	watching := downloadWatch{job: job.UID, progress: written, since: start}
	later := start.Add
	retried := job
	retried.Status.Failed = 1
	another := stagingJob("another", "key", job.Status)

	tests := map[string]struct {
		previous    downloadWatch
		watched     bool
		job         batchv1.Job
		progress    stagedProgress
		now         time.Time
		wantSince   time.Time
		wantRestart bool
	}{
		"first seen":                     {job: job, progress: written, now: later(time.Hour), wantSince: later(time.Hour)},
		"no change, under the timeout":   {previous: watching, watched: true, job: job, progress: written, now: later(timeout - time.Second), wantSince: start},
		"no change for the timeout":      {previous: watching, watched: true, job: job, progress: written, now: later(timeout), wantSince: start, wantRestart: true},
		"a file grew":                    {previous: watching, watched: true, job: job, progress: stagedProgress{entries: 3, allocated: 8192, newest: start}, now: later(time.Hour), wantSince: later(time.Hour)},
		"a file was written in place":    {previous: watching, watched: true, job: job, progress: stagedProgress{entries: 3, allocated: 4096, newest: later(time.Minute)}, now: later(time.Hour), wantSince: later(time.Hour)},
		"a file was added":               {previous: watching, watched: true, job: job, progress: stagedProgress{entries: 4, allocated: 4096, newest: start}, now: later(time.Hour), wantSince: later(time.Hour)},
		"the Job started another Pod":    {previous: watching, watched: true, job: retried, progress: written, now: later(time.Hour), wantSince: later(time.Hour)},
		"another Job writes":             {previous: watching, watched: true, job: another, progress: written, now: later(time.Hour), wantSince: later(time.Hour)},
		"the same time in another zone":  {previous: watching, watched: true, job: job, progress: stagedProgress{entries: 3, allocated: 4096, newest: start.In(time.FixedZone("IST", 2*3600))}, now: later(timeout), wantSince: start, wantRestart: true},
		"not watched, though remembered": {previous: watching, job: job, progress: written, now: later(time.Hour), wantSince: later(time.Hour)},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			watch, restart := nextWatch(tc.previous, tc.watched, &tc.job, tc.progress, tc.now, timeout)
			require.Equal(t, tc.wantRestart, restart)
			require.Equal(t, tc.wantSince, watch.since)
			require.Equal(t, tc.job.UID, watch.job)
			require.Equal(t, tc.job.Status.Failed, watch.attempt)
			require.True(t, watch.progress.equal(tc.progress))
		})
	}
}

func TestRunningDownload(t *testing.T) {
	ready := batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))}
	older, newer := stagingJob("older", "key", ready), stagingJob("newer", "key", ready)
	older.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC))
	newer.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 10, 9, 5, 0, 0, time.UTC))
	inPlace := stagingJob("in-place", "key", ready)
	inPlace.Spec.Template.Spec.Containers[0].VolumeMounts[0].SubPath = "models/key"
	deleting := stagingJob("deleting", "key", ready)
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	failed := stagingJob("failed", "key", batchv1.JobStatus{Ready: ptr.To(int32(1)), Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}})

	require.Nil(t, runningDownload(nil))
	require.Nil(t, runningDownload([]batchv1.Job{
		stagingJob("starting", "key", batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(0))}),
		stagingJob("no ready count", "key", batchv1.JobStatus{Active: 1}),
		stagingJob("succeeded", "key", batchv1.JobStatus{Succeeded: 1, Ready: ptr.To(int32(1))}),
		failed, inPlace, deleting,
	}), "a Pod that has not started, a finished Job, one that writes in place and one being deleted do not count")
	require.Equal(t, "newer", runningDownload([]batchv1.Job{newer, older}).Name)
	require.Equal(t, "newer", runningDownload([]batchv1.Job{older, newer}).Name)
}

func TestStagedProgress(t *testing.T) {
	root := t.TempDir()
	helper := NewFileSystemHelper(filepath.Join(root, "models"))
	progress := func() stagedProgress {
		t.Helper()
		p, err := helper.stagedProgress("key")
		require.NoError(t, err)
		return p
	}
	require.Equal(t, stagedProgress{}, progress(), "a folder that is not there yet")

	folder := filepath.Join(root, stagingFolder, "key")
	require.NoError(t, os.MkdirAll(folder, 0o750))
	pinned := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	pin := func(paths ...string) {
		t.Helper()
		for _, path := range paths {
			require.NoError(t, os.Chtimes(path, pinned, pinned))
		}
	}
	file := filepath.Join(folder, "model.safetensors.incomplete")
	require.NoError(t, os.WriteFile(file, []byte("a"), 0o600))
	pin(file, folder)
	first := progress()
	require.Equal(t, 2, first.entries)
	require.True(t, first.newest.Equal(pinned))
	require.True(t, progress().equal(first), "nothing written, nothing changed")

	// A download that created its file at full size and fills it: only the space it takes grows.
	require.NoError(t, os.Truncate(file, 1<<20))
	pin(file)
	sparse := progress()
	f, err := os.OpenFile(file, os.O_WRONLY, 0) // #nosec G304 -- a file in the test's temporary folder
	require.NoError(t, err)
	_, err = f.WriteAt(make([]byte, 256<<10), 512<<10)
	require.NoError(t, err)
	require.NoError(t, f.Sync())
	require.NoError(t, f.Close())
	pin(file)
	filled := progress()
	require.Equal(t, sparse.entries, filled.entries)
	require.True(t, sparse.newest.Equal(filled.newest))
	require.Greater(t, filled.allocated, sparse.allocated, "writing into a file at its full size")

	require.NoError(t, os.Chtimes(file, pinned, pinned.Add(time.Second)))
	require.True(t, progress().newest.Equal(pinned.Add(time.Second)), "a write that takes no new space")

	require.NoError(t, os.WriteFile(filepath.Join(folder, "config.json"), nil, 0o600))
	pin(filepath.Join(folder, "config.json"), folder)
	require.Equal(t, filled.entries+1, progress().entries, "an empty file")
}

func TestRestartDownload(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	job := stagingJob("download", "key", batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))})
	pod := func(name, jobUID string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "localmodelcache-jobs", Name: name, Labels: map[string]string{batchv1.ControllerUidLabel: jobUID}},
			Status:     corev1.PodStatus{Phase: phase},
		}
		if deleting {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			pod.Finalizers = []string{"batch.kubernetes.io/job-tracking"}
		}
		return pod
	}
	var deleted []string
	var grace []int64
	cl := interceptor.NewClient(fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		pod("running", string(job.UID), corev1.PodRunning, false),
		pod("failed-before", string(job.UID), corev1.PodFailed, false),
		pod("terminating", string(job.UID), corev1.PodRunning, true),
		pod("of-another-job", "uid-other", corev1.PodRunning, false),
	).Build(), interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			options := &client.DeleteOptions{}
			options.ApplyOptions(opts)
			deleted = append(deleted, obj.GetName())
			grace = append(grace, ptr.Deref(options.GracePeriodSeconds, -1))
			return c.Delete(ctx, obj, opts...)
		},
	})
	reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: cl, Log: logr.Discard()}

	require.NoError(t, reconciler.restartDownload(t.Context(), &job, "key", 15*time.Minute))
	require.Equal(t, []string{"running"}, deleted, "only the Pod of the Job that still runs")
	require.Equal(t, []int64{1}, grace)
}

func TestRestartStalledDownloads(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	previousNamespace := jobNamespace
	jobNamespace = "localmodelcache-jobs"
	t.Cleanup(func() { jobNamespace = previousNamespace })
	mock := newMockFileSystem()
	previous := fsHelper
	fsHelper = mock
	t.Cleanup(func() { fsHelper = previous })

	hung := stagingJob("hung", "hung", batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))})
	busy := stagingJob("busy", "busy", hung.Status)
	pod := func(name string, job batchv1.Job) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: job.Namespace, Name: name, Labels: map[string]string{batchv1.ControllerUidLabel: string(job.UID)}},
			Status:     corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&hung, &busy, pod("hung-pod", hung), pod("busy-pod", busy)).Build()
	reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: cl, Log: logr.Discard()}
	node := &v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: "worker"}}
	mock.setGrowing("busy", true)
	exists := func(name string) bool {
		return cl.Get(t.Context(), client.ObjectKey{Namespace: "localmodelcache-jobs", Name: name}, &corev1.Pod{}) == nil
	}
	start := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)

	require.NoError(t, reconciler.restartStalledDownloads(t.Context(), node, 0, start))
	require.Nil(t, reconciler.watches, "0 turns it off")

	require.NoError(t, reconciler.restartStalledDownloads(t.Context(), node, 15*time.Minute, start))
	require.NoError(t, reconciler.restartStalledDownloads(t.Context(), node, 15*time.Minute, start.Add(14*time.Minute)))
	require.True(t, exists("hung-pod"))
	require.NoError(t, reconciler.restartStalledDownloads(t.Context(), node, 15*time.Minute, start.Add(15*time.Minute)))
	require.False(t, exists("hung-pod"), "nothing written for the timeout")
	require.True(t, exists("busy-pod"), "a download that writes goes on")
	require.Equal(t, start.Add(15*time.Minute), reconciler.watches["hung"].since, "the clock starts again for the next Pod")

	require.NoError(t, cl.Delete(t.Context(), &busy))
	require.NoError(t, reconciler.restartStalledDownloads(t.Context(), node, 15*time.Minute, start.Add(16*time.Minute)))
	require.NotContains(t, reconciler.watches, "busy", "a folder without a running download is forgotten")
}
