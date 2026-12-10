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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/controller/v1alpha1/localmodel/jobs"
)

// Labels of download Jobs.
const (
	modelLabel          = "model"
	modelNamespaceLabel = "modelNamespace"
	nodeLabel           = "node"
	storageKeyLabel     = "storageKey"
)

// downloadSpecAnnotation records on a download Job the settings that a ClusterStorageContainer gave
// it (jobs.Download.Spec).
var downloadSpecAnnotation = constants.InternalAnnotationsPrefix + "/download-spec"

// maxCompletedJobs limits how often a finished download is repeated while its Jobs exist, which
// jobTTLSecondsAfterFinished bounds. It stops an endless loop when the Job writes to a directory
// that is not the one the agent sees.
const maxCompletedJobs = 2

// downloadJobLabels identify the download Job of a model on a node. A label value cannot hold
// the status key (namespace/name), so the namespace has its own label.
func downloadJobLabels(model *v1alpha1.LocalModelInfo, node string) map[string]string {
	labels := map[string]string{
		modelLabel:      jobs.LabelValue(model.ModelName),
		nodeLabel:       jobs.LabelValue(node),
		storageKeyLabel: model.StorageKey(),
	}
	if model.Namespace != "" {
		labels[modelNamespaceLabel] = model.Namespace
	}
	return labels
}

// isJobOf reports whether the Job downloads the model. Caches of the same name differ in their
// namespace or their source URI.
func isJobOf(job *batchv1.Job, model *v1alpha1.LocalModelInfo) bool {
	for _, key := range []string{modelLabel, modelNamespaceLabel, storageKeyLabel} {
		if job.Labels[key] != downloadJobLabels(model, "")[key] {
			return false
		}
	}
	return true
}

func listDownloadJobs(ctx context.Context, reader client.Reader, labels client.MatchingLabels) ([]batchv1.Job, error) {
	list := &batchv1.JobList{}
	if err := reader.List(ctx, list, client.InNamespace(jobNamespace), labels); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// groupByFolder groups the models that share a folder, which are those with the same source.
func groupByFolder(models []v1alpha1.LocalModelInfo) [][]v1alpha1.LocalModelInfo {
	var groups [][]v1alpha1.LocalModelInfo
	index := map[string]int{}
	for _, model := range models {
		storageKey := model.StorageKey()
		i, ok := index[storageKey]
		if !ok {
			i = len(groups)
			index[storageKey] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], model)
	}
	return groups
}

func sameStatus(models []v1alpha1.LocalModelInfo, status v1alpha1.ModelStatus) map[string]v1alpha1.ModelStatus {
	statuses := make(map[string]v1alpha1.ModelStatus, len(models))
	for i := range models {
		statuses[models[i].GetStatusKey()] = status
	}
	return statuses
}

// nextDownload decides what the folder that models share needs next. It returns either the
// status of all of them, or the models to try to start a download for, in order.
//
// folderJobs are the Jobs of the folder. One that has not finished decides, or else the newest.
// Each model gets a Job of its own after the Jobs of others failed, since its credentials may work
// where theirs did not. A failed Job is not retried until it is deleted: the Job has retried
// already, and it expires after jobTTLSecondsAfterFinished.
func nextDownload(models []v1alpha1.LocalModelInfo, folderExists bool, previous map[string]v1alpha1.ModelStatus, folderJobs []batchv1.Job) (v1alpha1.ModelStatus, []v1alpha1.LocalModelInfo) {
	if len(folderJobs) == 0 {
		// The Jobs of a finished download expire. A download moves the folder into place only once
		// it finished, so a folder whose models have no status, as on a new LocalModelNode, is
		// complete. One with another status may be what a download of an earlier version, which
		// wrote in place, left when it stopped.
		downloaded := slices.ContainsFunc(models, func(model v1alpha1.LocalModelInfo) bool {
			return previous[model.GetStatusKey()] == v1alpha1.ModelDownloaded
		})
		known := slices.ContainsFunc(models, func(model v1alpha1.LocalModelInfo) bool {
			_, ok := previous[model.GetStatusKey()]
			return ok
		})
		if folderExists && (downloaded || !known) {
			return v1alpha1.ModelDownloaded, nil
		}
		return "", models
	}

	completed := 0
	for i := range folderJobs {
		switch {
		case folderJobs[i].Status.Succeeded > 0:
			completed++
		case !jobFailed(&folderJobs[i]):
			return getModelStatusFromJobStatus(folderJobs[i].Status), nil
		}
	}
	latest := newestJob(folderJobs)
	if latest.Status.Succeeded > 0 {
		if folderExists {
			return v1alpha1.ModelDownloaded, nil
		}
		// The folder was removed after the download.
		if completed >= maxCompletedJobs {
			return v1alpha1.ModelDownloadError, nil
		}
		// Download it again with the credentials that worked.
		for i := range models {
			if isJobOf(&latest, &models[i]) {
				return "", models[i : i+1]
			}
		}
		return "", models
	}

	untried := slices.DeleteFunc(slices.Clone(models), func(model v1alpha1.LocalModelInfo) bool {
		return slices.ContainsFunc(folderJobs, func(job batchv1.Job) bool { return isJobOf(&job, &model) })
	})
	if len(untried) == 0 {
		return v1alpha1.ModelDownloadError, nil
	}
	return "", untried
}

// replacedJobs sorts out the Jobs of a folder that were made with other download settings than
// spec, because a ClusterStorageContainer was created, changed or deleted since. Such a Job that
// has not succeeded is replaced, unless a Pod of it runs, so that fixing a ClusterStorageContainer
// takes effect: a failed one no longer counts, and the others are returned to be deleted first.
// wait reports that a replaced Job is not gone yet, so that two Jobs never write the folder.
func replacedJobs(folderJobs []batchv1.Job, spec string) (current, remove []batchv1.Job, wait bool) {
	for i := range folderJobs {
		job := &folderJobs[i]
		switch {
		case job.Annotations[downloadSpecAnnotation] == spec || job.Status.Succeeded > 0:
			current = append(current, *job)
		case !job.DeletionTimestamp.IsZero():
			wait = true
		case jobFailed(job):
		case job.Status.Ready != nil && *job.Status.Ready > 0:
			current = append(current, *job)
		default:
			remove = append(remove, *job)
			wait = true
		}
	}
	return current, remove, wait
}

// publishDownload moves the download of a folder into place once its newest Job has finished it in
// the staging folder, and reports whether the model's folder exists. A folder that a Pod on the node
// reads is replaced only once the Pod stops.
func (c *LocalModelNodeReconciler) publishDownload(storageKey string, folderExists bool, folderJobs []batchv1.Job, report usageReport) (bool, error) {
	if !finishedInStaging(folderJobs) || (folderExists && report.mayBeInUse(storageKey)) {
		return folderExists, nil
	}
	staged, err := fsHelper.hasStagedModel(storageKey)
	if err != nil || !staged {
		return folderExists, err
	}
	c.Log.Info("Moving a finished download into place", "storageKey", storageKey, "replaces", folderExists)
	if err := fsHelper.publishModel(storageKey); err != nil {
		return folderExists, fmt.Errorf("move the download of %s into place: %w", storageKey, err)
	}
	return true, nil
}

// finishedInStaging reports whether the newest download Job of a folder succeeded into the staging
// folder and no other one runs. Jobs of earlier versions wrote to the model's folder itself.
func finishedInStaging(folderJobs []batchv1.Job) bool {
	if len(folderJobs) == 0 || slices.ContainsFunc(folderJobs, func(job batchv1.Job) bool { return job.Status.Succeeded == 0 && !jobFailed(&job) }) {
		return false
	}
	latest := newestJob(folderJobs)
	if latest.Status.Succeeded == 0 {
		return false
	}
	for _, container := range latest.Spec.Template.Spec.Containers {
		for _, mount := range container.VolumeMounts {
			if mount.Name == constants.PvcSourceMountName && strings.HasPrefix(mount.SubPath, stagingFolder+"/") {
				return true
			}
		}
	}
	return false
}

// removeUnvouchedStaging removes the staging folder of a model that no download Job can finish or
// vouch for any more: what a download that failed or stopped left, or a finished copy whose Job
// expired before it could replace the folder that Pods read.
func (c *LocalModelNodeReconciler) removeUnvouchedStaging(ctx context.Context, node, storageKey string, folderJobs []batchv1.Job) error {
	staged, err := fsHelper.hasStagedModel(storageKey)
	if err != nil || !staged {
		return err
	}
	vouched := func(jobs []batchv1.Job) bool {
		return finishedInStaging(jobs) || slices.ContainsFunc(jobs, func(job batchv1.Job) bool { return job.Status.Succeeded == 0 && !jobFailed(&job) })
	}
	if vouched(folderJobs) {
		return nil
	}
	// The informer may not know a Job that was created a moment ago.
	live, err := listDownloadJobs(ctx, c.APIReader, client.MatchingLabels{nodeLabel: jobs.LabelValue(node), storageKeyLabel: storageKey})
	if err != nil || vouched(live) {
		return err
	}
	c.Log.Info("Removing a staging folder that no download Job vouches for", "storageKey", storageKey)
	return fsHelper.removeStaged(storageKey)
}

// newestJob returns the Job created last, and of Jobs created in the same second one that succeeded.
func newestJob(jobs []batchv1.Job) batchv1.Job {
	return slices.MaxFunc(jobs, func(a, b batchv1.Job) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), cmp.Compare(a.Status.Succeeded, b.Status.Succeeded))
	})
}

// downloadFailure is why the download of a model folder failed, which the Pods that wait for the
// folder are told.
type downloadFailure struct {
	// job is the download Job that failed, if there is one.
	job *batchv1.Job
	// cause tells what failed, and what to do about it.
	cause string
}

// failureOf tells why the Jobs of a folder have not downloaded it, as nextDownload decides: a Job
// that has not finished retries a Pod that failed, or else the newest Job failed, or the downloads
// succeeded but the folder never appeared. It returns nil when no Job failed.
func failureOf(folderJobs []batchv1.Job) *downloadFailure {
	if len(folderJobs) == 0 {
		return nil
	}
	if i := slices.IndexFunc(folderJobs, func(job batchv1.Job) bool { return job.Status.Succeeded == 0 && !jobFailed(&job) }); i >= 0 {
		job := folderJobs[i]
		if job.Status.Failed == 0 {
			return nil
		}
		return &downloadFailure{job: &job, cause: fmt.Sprintf(
			"a Pod of its Job %s failed, and the Job retries. The Job's log in namespace %s tells why", job.Name, job.Namespace)}
	}
	latest := newestJob(folderJobs)
	if latest.Status.Succeeded > 0 {
		completed := 0
		for i := range folderJobs {
			if folderJobs[i].Status.Succeeded > 0 {
				completed++
			}
		}
		if completed < maxCompletedJobs {
			return nil
		}
		return &downloadFailure{job: &latest, cause: "its Jobs succeeded, but the model's folder did not appear. " +
			"The path of the node group's volume differs from the node agent's hostPath"}
	}
	cause := "its Job " + latest.Name + " failed"
	if i := slices.IndexFunc(latest.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue && condition.Reason != ""
	}); i >= 0 {
		condition := latest.Status.Conditions[i]
		cause += " (" + condition.Reason
		if condition.Message != "" {
			cause += ": " + condition.Message
		}
		cause += ")"
	}
	cause += fmt.Sprintf(". Read its log in namespace %s, fix the cause and delete the Job: the node agent then starts "+
		"a new one, as it does once the Job expires", latest.Namespace)
	return &downloadFailure{job: &latest, cause: cause}
}

func jobFailed(job *batchv1.Job) bool {
	return slices.ContainsFunc(job.Status.Conditions, func(condition batchv1.JobCondition) bool {
		return condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue
	})
}

// launchErrorStatus tells an error that someone has to fix from one that may pass.
func launchErrorStatus(err error) v1alpha1.ModelStatus {
	if errors.Is(err, errInvalidImagePullSecret) || apierrors.IsInvalid(err) || apierrors.IsForbidden(err) ||
		apierrors.IsBadRequest(err) || apierrors.IsNotFound(err) {
		return v1alpha1.ModelDownloadError
	}
	return v1alpha1.ModelDownloadPending
}

// downloadModels starts the Jobs that download missing models, moves finished downloads into
// place, and returns the state of every model, which the caller records in the status of the
// LocalModelNode, and why the download of each missing folder failed, by storage key. A model that
// cannot be downloaded does not hold up the others. A folder that a Pod on the node may use is not
// replaced.
func (c *LocalModelNodeReconciler) downloadModels(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, report usageReport) (map[string]v1alpha1.ModelStatus, map[string]downloadFailure, error) {
	nodeJobs, err := listDownloadJobs(ctx, c.Client, client.MatchingLabels{nodeLabel: jobs.LabelValue(localModelNode.Name)})
	if err != nil {
		return localModelNode.Status.ModelStatus, nil, err
	}

	newStatus := map[string]v1alpha1.ModelStatus{}
	failures := map[string]downloadFailure{}
	var errs []error
	for _, models := range groupByFolder(localModelNode.Spec.LocalModels) {
		statuses, failure, err := c.downloadFolder(ctx, localModelNode, models, nodeJobs, report)
		maps.Copy(newStatus, statuses)
		errs = append(errs, err)
		if failure != nil {
			failures[models[0].StorageKey()] = *failure
		}
	}
	return newStatus, failures, errors.Join(errs...)
}

// downloadFolder starts the download of the folder that models share if it needs one, and
// returns the status of each model, and why the folder is missing when its download failed.
func (c *LocalModelNodeReconciler) downloadFolder(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, models []v1alpha1.LocalModelInfo, nodeJobs []batchv1.Job, report usageReport) (map[string]v1alpha1.ModelStatus, *downloadFailure, error) {
	storageKey := models[0].StorageKey()
	previous := localModelNode.Status.ModelStatus
	unchanged := sameStatus(models, v1alpha1.ModelDownloadPending)
	for key := range unchanged {
		if status, ok := previous[key]; ok {
			unchanged[key] = status
		}
	}

	folderExists, err := fsHelper.hasModelFolder(storageKey)
	if err != nil {
		return unchanged, nil, fmt.Errorf("check model folder %s: %w", storageKey, err)
	}
	folderJobs := slices.DeleteFunc(slices.Clone(nodeJobs), func(job batchv1.Job) bool { return job.Labels[storageKeyLabel] != storageKey })
	folderJobs, wait, err := c.replaceJobs(ctx, models[0].SourceModelUri, folderJobs)
	if err != nil || wait {
		return sameStatus(models, v1alpha1.ModelDownloadPending), nil, err
	}
	if folderExists, err = c.publishDownload(storageKey, folderExists, folderJobs, report); err != nil {
		return unchanged, nil, err
	}
	status, candidates := nextDownload(models, folderExists, previous, folderJobs)
	if len(candidates) > 0 {
		// The informer may not know a Job that was created a moment ago.
		folderJobs, err = listDownloadJobs(ctx, c.APIReader, client.MatchingLabels{
			nodeLabel: jobs.LabelValue(localModelNode.Name), storageKeyLabel: storageKey,
		})
		if err != nil {
			return unchanged, nil, fmt.Errorf("list download Jobs of model folder %s: %w", storageKey, err)
		}
		folderJobs, wait, err = c.replaceJobs(ctx, models[0].SourceModelUri, folderJobs)
		if err != nil || wait {
			return sameStatus(models, v1alpha1.ModelDownloadPending), nil, err
		}
		status, candidates = nextDownload(models, folderExists, previous, folderJobs)
	}
	if len(candidates) == 0 {
		if err := c.removeUnvouchedStaging(ctx, localModelNode.Name, storageKey, folderJobs); err != nil {
			c.Log.Error(err, "Cannot remove a staging folder that no download Job vouches for", "storageKey", storageKey)
		}
		var failure *downloadFailure
		if status == v1alpha1.ModelDownloadError && !folderExists {
			failure = failureOf(folderJobs)
		}
		return sameStatus(models, status), failure, nil
	}

	// Models whose Job failed before are not among the candidates.
	statuses := sameStatus(models, v1alpha1.ModelDownloadError)
	var failure *downloadFailure
	var errs []error
	for _, model := range candidates {
		job, err := c.launchJob(ctx, *localModelNode, model)
		if err == nil {
			return sameStatus(models, getModelStatusFromJobStatus(job.Status)), nil, nil
		}
		c.Log.Error(err, "Failed to launch download Job", "model", model.GetStatusKey(), "storageKey", storageKey)
		statuses[model.GetStatusKey()] = launchErrorStatus(err)
		if statuses[model.GetStatusKey()] == v1alpha1.ModelDownloadError && failure == nil {
			failure = &downloadFailure{cause: fmt.Sprintf("the node agent cannot start its download Job: %v", err)}
		}
		if !errors.Is(err, errInvalidImagePullSecret) {
			errs = append(errs, fmt.Errorf("launch download Job of %s: %w", model.GetStatusKey(), err))
		}
	}
	if failure == nil && len(candidates) < len(models) {
		// The Jobs of the others failed.
		failure = failureOf(slices.DeleteFunc(folderJobs, func(job batchv1.Job) bool { return !jobFailed(&job) }))
	}
	if folderExists {
		failure = nil
	}
	return statuses, failure, errors.Join(errs...)
}

// replaceJobs applies replacedJobs to the download Jobs of a source URI: it deletes the Jobs to
// replace and returns those that still count. Without the current settings, all of them count.
func (c *LocalModelNodeReconciler) replaceJobs(ctx context.Context, sourceModelUri string, folderJobs []batchv1.Job) ([]batchv1.Job, bool, error) {
	download, err := jobs.ResolveDownload(ctx, c.Client, storageInitializerConfig, sourceModelUri)
	if err != nil {
		c.Log.Error(err, "Cannot tell whether download Jobs are up to date", "sourceModelUri", sourceModelUri)
		return folderJobs, false, nil
	}
	current, remove, wait := replacedJobs(folderJobs, download.Spec)
	for i := range remove {
		c.Log.Info("Replacing a download Job made with other ClusterStorageContainer settings", "job", remove[i].Name)
		// Foreground, so that the Job stays until its Pod is gone and wait holds the next one.
		if err := c.Delete(ctx, &remove[i], client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
			return nil, true, fmt.Errorf("delete download Job %s: %w", remove[i].Name, err)
		}
	}
	return current, wait, nil
}
