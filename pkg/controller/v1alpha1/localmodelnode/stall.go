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
	"errors"
	"fmt"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/controller/v1alpha1/localmodel/jobs"
)

// downloadWatch is what the node agent last saw of a download Pod that runs.
type downloadWatch struct {
	job types.UID
	// attempt counts the failed Pods of the Job: a new Pod is a new attempt.
	attempt  int32
	progress stagedProgress
	// since is when the folder last changed, or when the node agent first saw the attempt run.
	since time.Time
}

func (p stagedProgress) equal(other stagedProgress) bool {
	return p.entries == other.entries && p.allocated == other.allocated && p.newest.Equal(other.newest)
}

// nextWatch returns what to remember of a download Pod that runs, and whether it wrote nothing to
// its folder for the timeout. Another Job, another attempt or a change in the folder starts the
// clock again.
func nextWatch(previous downloadWatch, watched bool, job *batchv1.Job, progress stagedProgress, now time.Time, timeout time.Duration) (downloadWatch, bool) {
	next := downloadWatch{job: job.UID, attempt: job.Status.Failed, progress: progress, since: now}
	if !watched || previous.job != next.job || previous.attempt != next.attempt || !previous.progress.equal(progress) {
		return next, false
	}
	next.since = previous.since
	return next, now.Sub(previous.since) >= timeout
}

// writesToStaging reports whether a download Job writes to its staging folder. Jobs of earlier
// versions wrote to the model's folder itself.
func writesToStaging(job *batchv1.Job) bool {
	for _, container := range job.Spec.Template.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.Name == constants.PvcSourceMountName && strings.HasPrefix(mount.SubPath, stagingFolder+"/") {
				return true
			}
		}
	}
	return false
}

// runningDownload returns the newest Job of a folder whose Pod runs a download into its staging
// folder, or nil. A Pod that has not started, as while its image is pulled, does not count.
func runningDownload(folderJobs []batchv1.Job) *batchv1.Job {
	var running *batchv1.Job
	for i := range folderJobs {
		job := &folderJobs[i]
		if job.Status.Succeeded > 0 || jobFailed(job) || !job.DeletionTimestamp.IsZero() ||
			job.Status.Ready == nil || *job.Status.Ready == 0 || !writesToStaging(job) {
			continue
		}
		if running == nil || job.CreationTimestamp.After(running.CreationTimestamp.Time) {
			running = job
		}
	}
	return running
}

// restartStalledDownloads restarts the download Pods on the node that wrote nothing to their folder
// for the timeout. Their Job counts each as a failed attempt and starts another Pod in the same
// folder, so a download that hangs every time fails its Job. A timeout of zero turns it off.
func (c *LocalModelNodeReconciler) restartStalledDownloads(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, timeout time.Duration, now time.Time) error {
	if timeout <= 0 {
		c.watches = nil
		return nil
	}
	nodeJobs, err := listDownloadJobs(ctx, c.Client, client.MatchingLabels{nodeLabel: jobs.LabelValue(localModelNode.Name)})
	if err != nil {
		return err
	}
	byFolder := map[string][]batchv1.Job{}
	for _, job := range nodeJobs {
		byFolder[job.Labels[storageKeyLabel]] = append(byFolder[job.Labels[storageKeyLabel]], job)
	}

	watches := map[string]downloadWatch{}
	var errs []error
	for storageKey, folderJobs := range byFolder {
		job := runningDownload(folderJobs)
		if job == nil {
			continue
		}
		progress, err := fsHelper.stagedProgress(storageKey)
		if err != nil {
			errs = append(errs, fmt.Errorf("read the staging folder of %s: %w", storageKey, err))
			continue
		}
		previous, watched := c.watches[storageKey]
		watch, stalled := nextWatch(previous, watched, job, progress, now, timeout)
		if stalled {
			if err := c.restartDownload(ctx, job, storageKey, now.Sub(watch.since)); err != nil {
				errs = append(errs, err)
			} else {
				watch.since = now
			}
		}
		watches[storageKey] = watch
	}
	c.watches = watches
	return errors.Join(errs...)
}

// restartDownload deletes the Pods of a download Job that have not finished, so that the Job
// starts another. The download image ignores SIGTERM, so a longer grace period would only let the
// next Pod start while this one still writes.
func (c *LocalModelNodeReconciler) restartDownload(ctx context.Context, job *batchv1.Job, storageKey string, quiet time.Duration) error {
	pods := &corev1.PodList{}
	if err := c.APIReader.List(ctx, pods, client.InNamespace(job.Namespace), client.MatchingLabels{batchv1.ControllerUidLabel: string(job.UID)}); err != nil {
		return fmt.Errorf("list the Pods of download Job %s: %w", job.Name, err)
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if podFinished(pod) || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		c.Log.Info("Restarting a download Pod that wrote nothing to its folder", "for", quiet.Round(time.Second).String(),
			"job", job.Name, "pod", pod.Name, "storageKey", storageKey)
		if err := c.Delete(ctx, pod, client.GracePeriodSeconds(1)); client.IgnoreNotFound(err) != nil {
			return fmt.Errorf("delete download Pod %s: %w", pod.Name, err)
		}
	}
	return nil
}
