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
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

// ModelDownloadErrorReason is the reason of the Warning event on a Pod that waits for a model whose
// download to its node failed.
const ModelDownloadErrorReason = "ModelDownloadError"

// maxEventNote is the longest note that the API server takes for an event.
const maxEventNote = 1024

// podFolder is a model folder that a Pod waits for.
type podFolder struct {
	pod        types.UID
	storageKey string
}

// warnWaitingPods records a Warning event on each Pod on the node that has not started and waits
// for a model folder whose download failed. The kubelet's own events on such a Pod only say that
// the folder is missing, as they do while the model downloads. waiting holds those Pods by the
// storage key of the folder, and failures why each folder that is missing failed to download.
//
// A Pod is told once about each cause: a new Job that fails, or a Job that stops retrying, is told
// again.
func (c *LocalModelNodeReconciler) warnWaitingPods(localModelNode *v1alpha1.LocalModelNode, waiting map[string][]*corev1.Pod, failures map[string]downloadFailure) {
	if c.Recorder == nil {
		return
	}
	warned := map[podFolder]string{}
	for _, models := range groupByFolder(localModelNode.Spec.LocalModels) {
		storageKey := models[0].StorageKey()
		failure, failed := failures[storageKey]
		if !failed || len(waiting[storageKey]) == 0 {
			continue
		}
		note := waitingNote(models, localModelNode.Name, failure)
		// A nil *batchv1.Job in the interface is not a nil object.
		var related runtime.Object
		if failure.job != nil {
			related = failure.job
		}
		for _, pod := range waiting[storageKey] {
			key := podFolder{pod: pod.UID, storageKey: storageKey}
			warned[key] = note
			if c.warned[key] == note {
				continue
			}
			c.Recorder.Eventf(pod, related, corev1.EventTypeWarning, ModelDownloadErrorReason, "Download", "%s", note)
		}
	}
	c.warned = warned
}

// waitingNote is the note of the event on a Pod that waits for the folder of models whose download
// failed.
func waitingNote(models []v1alpha1.LocalModelInfo, node string, failure downloadFailure) string {
	names := make([]string, 0, len(models))
	for i := range models {
		names = append(names, models[i].GetStatusKey())
	}
	subject := "model " + names[0]
	if len(names) > 1 {
		subject = "models " + strings.Join(names, ", ")
	}
	note := fmt.Sprintf("Waits for the %s (%s), whose download to node %s failed: %s.", subject, models[0].SourceModelUri, node, failure.cause)
	return truncateNote(note, maxEventNote)
}

// truncateNote shortens a note to at most limit bytes, without cutting a character in two.
func truncateNote(note string, limit int) string {
	if len(note) <= limit {
		return note
	}
	const ellipsis = "..."
	cut := limit - len(ellipsis)
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}
	return note[:cut] + ellipsis
}
