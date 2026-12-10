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
	"reflect"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

func TestNextDownload(t *testing.T) {
	const uri = "hf://org/model"
	a := v1alpha1.LocalModelInfo{ModelName: "a", SourceModelUri: uri}
	b := v1alpha1.LocalModelInfo{ModelName: "b", Namespace: "team", SourceModelUri: uri}
	// A namespace cache with the name of a cluster cache.
	teamA := v1alpha1.LocalModelInfo{ModelName: "a", Namespace: "team", SourceModelUri: uri}

	// Jobs are listed oldest first.
	var minute int
	job := func(model v1alpha1.LocalModelInfo, status batchv1.JobStatus) batchv1.Job {
		minute++
		return batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{
				Name:              fmt.Sprintf("job-%d", minute),
				Labels:            downloadJobLabels(&model, "worker"),
				CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)),
			},
			Status: status,
		}
	}
	// Timestamps have a resolution of one second.
	sameSecond := func(jobs ...batchv1.Job) []batchv1.Job {
		for i := range jobs {
			jobs[i].CreationTimestamp = jobs[0].CreationTimestamp
		}
		return jobs
	}
	succeeded := batchv1.JobStatus{Succeeded: 1}
	failed := batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	running := batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))}
	retrying := batchv1.JobStatus{Active: 1, Failed: 1}
	downloaded := map[string]v1alpha1.ModelStatus{"a": v1alpha1.ModelDownloaded}

	tests := map[string]struct {
		models         []v1alpha1.LocalModelInfo
		folderExists   bool
		previous       map[string]v1alpha1.ModelStatus
		jobs           []batchv1.Job
		wantStatus     v1alpha1.ModelStatus
		wantCandidates []v1alpha1.LocalModelInfo
	}{
		"nothing yet": {
			models:         []v1alpha1.LocalModelInfo{a, b},
			wantCandidates: []v1alpha1.LocalModelInfo{a, b},
		},
		"a folder that an earlier download may have left incomplete": {
			models: []v1alpha1.LocalModelInfo{a}, folderExists: true,
			previous:       map[string]v1alpha1.ModelStatus{"a": v1alpha1.ModelDownloading},
			wantCandidates: []v1alpha1.LocalModelInfo{a},
		},
		"a folder without a Job or status is complete, as on a new LocalModelNode": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			wantStatus: v1alpha1.ModelDownloaded,
		},
		"the Job of a finished download expired": {
			models: []v1alpha1.LocalModelInfo{a}, folderExists: true, previous: downloaded,
			wantStatus: v1alpha1.ModelDownloaded,
		},
		"a new cache of a downloaded URI": {
			models: []v1alpha1.LocalModelInfo{b, a}, folderExists: true, previous: downloaded,
			wantStatus: v1alpha1.ModelDownloaded,
		},
		"the folder was lost after its Job expired": {
			models: []v1alpha1.LocalModelInfo{a}, previous: downloaded,
			wantCandidates: []v1alpha1.LocalModelInfo{a},
		},
		"running": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       []batchv1.Job{job(a, running)},
			wantStatus: v1alpha1.ModelDownloading,
		},
		"a running Job counts more than an old status": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true, previous: downloaded,
			jobs:       []batchv1.Job{job(b, running)},
			wantStatus: v1alpha1.ModelDownloading,
		},
		"a Job that still retries is not replaced": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       []batchv1.Job{job(a, retrying)},
			wantStatus: v1alpha1.ModelDownloadError,
		},
		"succeeded": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       []batchv1.Job{job(b, succeeded)},
			wantStatus: v1alpha1.ModelDownloaded,
		},
		"another cache of the URI tries after a failure": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:           []batchv1.Job{job(a, failed)},
			wantCandidates: []v1alpha1.LocalModelInfo{b},
		},
		"a namespace cache of the same name tries after a failure": {
			models: []v1alpha1.LocalModelInfo{a, teamA}, folderExists: true,
			jobs:           []batchv1.Job{job(a, failed)},
			wantCandidates: []v1alpha1.LocalModelInfo{teamA},
		},
		"all failed": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       []batchv1.Job{job(a, failed), job(b, failed)},
			wantStatus: v1alpha1.ModelDownloadError,
		},
		"one succeeded after another failed": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       []batchv1.Job{job(a, failed), job(b, succeeded)},
			wantStatus: v1alpha1.ModelDownloaded,
		},
		"the folder was lost": {
			models:         []v1alpha1.LocalModelInfo{a},
			jobs:           []batchv1.Job{job(a, succeeded)},
			previous:       downloaded,
			wantCandidates: []v1alpha1.LocalModelInfo{a},
		},
		"the folder was lost, and only one cache could download it": {
			models:         []v1alpha1.LocalModelInfo{a, b},
			jobs:           []batchv1.Job{job(a, failed), job(b, succeeded)},
			wantCandidates: []v1alpha1.LocalModelInfo{b},
		},
		"the folder was lost again": {
			models:     []v1alpha1.LocalModelInfo{a},
			jobs:       []batchv1.Job{job(a, succeeded), job(a, succeeded)},
			previous:   downloaded,
			wantStatus: v1alpha1.ModelDownloadError,
		},
		"the new download, started in the second the old one finished": {
			models:     []v1alpha1.LocalModelInfo{a},
			jobs:       sameSecond(job(a, succeeded), job(a, running)),
			previous:   downloaded,
			wantStatus: v1alpha1.ModelDownloading,
		},
		"another cache tries in the second the first one failed": {
			models: []v1alpha1.LocalModelInfo{a, b}, folderExists: true,
			jobs:       sameSecond(job(a, failed), job(b, running)),
			wantStatus: v1alpha1.ModelDownloading,
		},
		"the new download after the folder was lost": {
			models:     []v1alpha1.LocalModelInfo{a},
			jobs:       []batchv1.Job{job(a, succeeded), job(a, running)},
			previous:   downloaded,
			wantStatus: v1alpha1.ModelDownloading,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			status, candidates := nextDownload(tc.models, tc.folderExists, tc.previous, tc.jobs)
			if status != tc.wantStatus || !reflect.DeepEqual(candidates, tc.wantCandidates) {
				t.Fatalf("nextDownload() = %q, %+v, want %q, %+v", status, candidates, tc.wantStatus, tc.wantCandidates)
			}
		})
	}
}

func TestIsJobOf(t *testing.T) {
	model := v1alpha1.LocalModelInfo{ModelName: "model", Namespace: "team", SourceModelUri: "hf://org/model"}
	with := func(change func(*v1alpha1.LocalModelInfo)) v1alpha1.LocalModelInfo {
		other := model
		change(&other)
		return other
	}
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Labels: downloadJobLabels(&model, "worker")}}
	for name, tc := range map[string]struct {
		model v1alpha1.LocalModelInfo
		want  bool
	}{
		"its model":                     {model, true},
		"another name":                  {with(func(m *v1alpha1.LocalModelInfo) { m.ModelName = "other" }), false},
		"another namespace":             {with(func(m *v1alpha1.LocalModelInfo) { m.Namespace = "other" }), false},
		"cluster-scoped, same name":     {with(func(m *v1alpha1.LocalModelInfo) { m.Namespace = "" }), false},
		"same name, another source URI": {with(func(m *v1alpha1.LocalModelInfo) { m.SourceModelUri = "hf://org/other" }), false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := isJobOf(job, &tc.model); got != tc.want {
				t.Fatalf("isJobOf() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestReplacedJobs(t *testing.T) {
	const spec = "current"
	job := func(name, jobSpec string, status batchv1.JobStatus, change ...func(*batchv1.Job)) batchv1.Job {
		j := batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: status}
		if jobSpec != "" {
			j.Annotations = map[string]string{downloadSpecAnnotation: jobSpec}
		}
		for _, c := range change {
			c(&j)
		}
		return j
	}
	failed := batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	backingOff := batchv1.JobStatus{Failed: 2, Ready: ptr.To(int32(0))}
	running := batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))}
	deleting := func(j *batchv1.Job) { j.DeletionTimestamp = ptr.To(metav1.Now()) }
	names := func(jobs []batchv1.Job) []string {
		out := make([]string, 0, len(jobs))
		for _, j := range jobs {
			out = append(out, j.Name)
		}
		return out
	}

	tests := map[string]struct {
		jobs          []batchv1.Job
		spec          string
		current, drop []string
		wait          bool
	}{
		"same settings count, whatever their state": {
			jobs:    []batchv1.Job{job("pending", spec, batchv1.JobStatus{}), job("failed", spec, failed), job("done", spec, batchv1.JobStatus{Succeeded: 1})},
			spec:    spec,
			current: []string{"pending", "failed", "done"},
		},
		"a finished download is kept": {
			jobs: []batchv1.Job{job("done", "old", batchv1.JobStatus{Succeeded: 1})}, spec: spec, current: []string{"done"},
		},
		"a failed download no longer counts": {
			jobs: []batchv1.Job{job("failed", "old", failed)}, spec: spec,
		},
		"one made before the ClusterStorageContainer no longer counts": {
			jobs: []batchv1.Job{job("failed", "", failed)}, spec: spec,
		},
		"one made with a ClusterStorageContainer that is gone no longer counts": {
			jobs: []batchv1.Job{job("failed", "old", failed)},
		},
		"a download that has not started is deleted first": {
			jobs: []batchv1.Job{job("pending", "old", batchv1.JobStatus{})}, spec: spec, drop: []string{"pending"}, wait: true,
		},
		"a download that keeps failing is deleted first": {
			jobs: []batchv1.Job{job("retrying", "old", backingOff)}, spec: spec, drop: []string{"retrying"}, wait: true,
		},
		"a running download finishes with its settings": {
			jobs: []batchv1.Job{job("running", "old", running)}, spec: spec, current: []string{"running"},
		},
		"no new download while one is being deleted": {
			jobs: []batchv1.Job{job("deleting", "old", batchv1.JobStatus{}, deleting)}, spec: spec, wait: true,
		},
		"without a ClusterStorageContainer before and now nothing changes": {
			jobs: []batchv1.Job{job("failed", "", failed)}, current: []string{"failed"},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			current, drop, wait := replacedJobs(tc.jobs, tc.spec)
			if got := names(current); !reflect.DeepEqual(got, append([]string{}, tc.current...)) {
				t.Errorf("current = %v, want %v", got, tc.current)
			}
			if got := names(drop); !reflect.DeepEqual(got, append([]string{}, tc.drop...)) {
				t.Errorf("drop = %v, want %v", got, tc.drop)
			}
			if wait != tc.wait {
				t.Errorf("wait = %v, want %v", wait, tc.wait)
			}
		})
	}
}

func TestFinishedInStaging(t *testing.T) {
	var minute int
	job := func(subPath string, status batchv1.JobStatus) batchv1.Job {
		minute++
		return batchv1.Job{
			ObjectMeta: metav1.ObjectMeta{CreationTimestamp: metav1.NewTime(time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC))},
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				VolumeMounts: []corev1.VolumeMount{{Name: constants.PvcSourceMountName, SubPath: subPath}},
			}}}}},
			Status: status,
		}
	}
	const staged, inPlace = ".partial/1a2b", "models/1a2b"
	succeeded := batchv1.JobStatus{Succeeded: 1}
	failed := batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}
	running := batchv1.JobStatus{Active: 1}

	tests := map[string]struct {
		jobs []batchv1.Job
		want bool
	}{
		"no Job":                               {},
		"a download that succeeded":            {jobs: []batchv1.Job{job(staged, succeeded)}, want: true},
		"a download that runs":                 {jobs: []batchv1.Job{job(staged, running)}},
		"a download that failed":               {jobs: []batchv1.Job{job(staged, failed)}},
		"an earlier version wrote in place":    {jobs: []batchv1.Job{job(inPlace, succeeded)}},
		"a newer download failed":              {jobs: []batchv1.Job{job(staged, succeeded), job(staged, failed)}},
		"a newer download succeeded":           {jobs: []batchv1.Job{job(staged, failed), job(staged, succeeded)}, want: true},
		"another download still runs":          {jobs: []batchv1.Job{job(staged, running), job(staged, succeeded)}},
		"a download in place, then one staged": {jobs: []batchv1.Job{job(inPlace, succeeded), job(staged, succeeded)}, want: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := finishedInStaging(tc.jobs); got != tc.want {
				t.Fatalf("finishedInStaging() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestPublishDownload(t *testing.T) {
	const key = "1a2b"
	job := func(status batchv1.JobStatus) batchv1.Job {
		return batchv1.Job{
			Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{
				VolumeMounts: []corev1.VolumeMount{{Name: constants.PvcSourceMountName, SubPath: stagingFolder + "/" + key}},
			}}}}},
			Status: status,
		}
	}
	succeeded, running := []batchv1.Job{job(batchv1.JobStatus{Succeeded: 1})}, []batchv1.Job{job(batchv1.JobStatus{Active: 1})}
	unused := usageReport{inUse: sets.New[string](), complete: true}

	tests := map[string]struct {
		folderExists, staged   bool
		jobs                   []batchv1.Job
		report                 usageReport
		wantFolder, wantStaged bool
	}{
		"a finished download moves into place": {staged: true, jobs: succeeded, report: unused, wantFolder: true},
		"a download that runs stays staged":    {staged: true, jobs: running, report: unused, wantStaged: true},
		"it replaces a folder that no Pod uses": {
			folderExists: true, staged: true, jobs: succeeded, report: unused, wantFolder: true,
		},
		"it keeps the folder that a Pod uses": {
			folderExists: true, staged: true, jobs: succeeded, report: usageReport{inUse: sets.New(key), complete: true},
			wantFolder: true, wantStaged: true,
		},
		"it keeps the folder while any Pod may use it": {
			folderExists: true, staged: true, jobs: succeeded, report: usageReport{inUse: sets.New[string]()},
			wantFolder: true, wantStaged: true,
		},
		"a finished download that left nothing": {jobs: succeeded, report: unused},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mock := newMockFileSystem()
			previous := fsHelper
			fsHelper = mock
			t.Cleanup(func() { fsHelper = previous })
			if tc.folderExists {
				mock.mockModel(&MockFileInfo{name: key, isDir: true})
			}
			if tc.staged {
				if err := mock.prepareStaging(key); err != nil {
					t.Fatal(err)
				}
			}

			folderExists, err := (&LocalModelNodeReconciler{}).publishDownload(key, tc.folderExists, tc.jobs, tc.report)
			if err != nil {
				t.Fatal(err)
			}
			hasFolder, _ := mock.hasModelFolder(key)
			if folderExists != tc.wantFolder || hasFolder != tc.wantFolder || mock.isStaged(key) != tc.wantStaged {
				t.Fatalf("publishDownload() = %v, folder %v, staged %v; want folder %v, staged %v",
					folderExists, hasFolder, mock.isStaged(key), tc.wantFolder, tc.wantStaged)
			}
		})
	}
}

// downloadFolder tells why a folder that Pods wait for is missing, but not about a folder that
// exists, which Pods mount.
func TestDownloadFolderFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	previousNamespace := jobNamespace
	jobNamespace = "localmodelcache-jobs"
	t.Cleanup(func() { jobNamespace = previousNamespace })

	const uri = "hf://org/model"
	key := v1alpha1.GetStorageKey(uri, nil)
	model := v1alpha1.LocalModelInfo{ModelName: "qwen3", SourceModelUri: uri, NodeGroup: "gpu"}
	failedJob := batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen3-worker-1-abcde", Namespace: jobNamespace, Labels: downloadJobLabels(&model, "worker-1")},
		Status: batchv1.JobStatus{Failed: 7, Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "BackoffLimitExceeded"},
		}},
	}
	runningJob := failedJob
	runningJob.Status = batchv1.JobStatus{Active: 1, Ready: ptr.To(int32(1))}
	withSecret := model
	withSecret.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "missing"}}

	tests := map[string]struct {
		model        v1alpha1.LocalModelInfo
		jobs         []batchv1.Job
		folderExists bool
		previous     v1alpha1.ModelStatus
		wantStatus   v1alpha1.ModelStatus
		wantCause    string
		wantJob      bool
	}{
		"a failed download of a missing folder": {
			model: model, jobs: []batchv1.Job{failedJob},
			wantStatus: v1alpha1.ModelDownloadError, wantCause: "its Job qwen3-worker-1-abcde failed (BackoffLimitExceeded)", wantJob: true,
		},
		"a failed download of a folder that exists, which Pods mount": {
			model: model, jobs: []batchv1.Job{failedJob}, folderExists: true, previous: v1alpha1.ModelDownloading,
			wantStatus: v1alpha1.ModelDownloadError,
		},
		"a download Job that cannot start": {
			model:      withSecret,
			wantStatus: v1alpha1.ModelDownloadError, wantCause: `the node agent cannot start its download Job: invalid image pull secret: imagePullSecret "missing" not found`,
		},
		"a download Job that cannot start, of a folder that an earlier version may have left incomplete": {
			model: withSecret, folderExists: true, previous: v1alpha1.ModelDownloading,
			wantStatus: v1alpha1.ModelDownloadError,
		},
		"a download that runs": {
			model: model, jobs: []batchv1.Job{runningJob},
			wantStatus: v1alpha1.ModelDownloading,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			mock := newMockFileSystem()
			previous := fsHelper
			fsHelper = mock
			t.Cleanup(func() { fsHelper = previous })
			if tc.folderExists {
				mock.mockModel(&MockFileInfo{name: key, isDir: true})
			}
			builder := fake.NewClientBuilder().WithScheme(scheme)
			for i := range tc.jobs {
				builder = builder.WithObjects(&tc.jobs[i])
			}
			cl := builder.Build()
			reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: cl, Log: logr.Discard()}
			localModelNode := &v1alpha1.LocalModelNode{
				ObjectMeta: metav1.ObjectMeta{Name: "worker-1"},
				Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{tc.model}},
			}
			if tc.previous != "" {
				localModelNode.Status.ModelStatus = map[string]v1alpha1.ModelStatus{tc.model.GetStatusKey(): tc.previous}
			}

			statuses, failure, _ := reconciler.downloadFolder(t.Context(), localModelNode, localModelNode.Spec.LocalModels, tc.jobs, usageReport{inUse: sets.New[string](), complete: true})
			require.Equal(t, map[string]v1alpha1.ModelStatus{"qwen3": tc.wantStatus}, statuses)
			if tc.wantCause == "" {
				require.Nil(t, failure)
				return
			}
			require.NotNil(t, failure)
			require.Contains(t, failure.cause, tc.wantCause)
			require.Equal(t, tc.wantJob, failure.job != nil)
		})
	}
}
