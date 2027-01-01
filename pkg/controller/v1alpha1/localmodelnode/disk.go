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
	"io"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/controller/v1alpha1/localmodel/jobs"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
	lmcutils "github.com/talt5/localmodelcache/pkg/utils"
)

const (
	// CheckDiskCommand makes the node agent's program check the disk of the models and exit, as
	// CheckDisk does. The download Jobs run it first. Its arguments are those of CheckDisk.
	CheckDiskCommand = "check-model-disk"
	// checkDiskContainer is the init container of the download Jobs that runs it.
	checkDiskContainer = "model-disk-check"
	// notMountedExitCode is its exit code when no disk is mounted for the models. The Job fails at
	// once then, since its next Pod would find the same.
	notMountedExitCode = 3

	mountInfoFile = "/proc/self/mountinfo"
)

var (
	podName = os.Getenv("POD_NAME") // Name of the node agent's Pod, passed as an env variable via downward API

	// restartInterval is how long the node agent runs before it restarts to see the mounts of its node
	// again. A container keeps those it started with: it learns of a disk that is mounted later at the
	// hostPath itself, but not above it, nor of one that is unmounted.
	restartInterval = 10 * time.Minute
)

// mount is a line of /proc/<pid>/mountinfo.
type mount struct {
	id, parent string
	// device is the number of the filesystem's device.
	device string
	// root is the folder of the filesystem that is mounted at point.
	root, point string
	// source names the filesystem, such as /dev/nvme0n1p1.
	source string
}

var unescapeMountPath = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`).Replace

func parseMounts(mountInfo string) []mount {
	var mounts []mount
	for line := range strings.Lines(mountInfo) {
		fields := strings.Fields(line)
		// The optional fields before the separator vary in number.
		separator := slices.Index(fields, "-")
		if separator < 6 || len(fields) < separator+3 {
			continue
		}
		mounts = append(mounts, mount{
			id: fields[0], parent: fields[1], device: fields[2],
			root: unescapeMountPath(fields[3]), point: unescapeMountPath(fields[4]), source: fields[separator+2],
		})
	}
	return mounts
}

// mountAt returns the mount that a path shows: of those on top of each other, the last.
func mountAt(mounts []mount, point string) (mount, bool) {
	i := slices.IndexFunc(mounts, func(m mount) bool {
		return m.point == point && !slices.ContainsFunc(mounts, func(other mount) bool { return other.point == point && other.parent == m.id })
	})
	if i < 0 {
		return mount{}, false
	}
	return mounts[i], true
}

// mountPoint returns where on the node the filesystem of a hostPath is mounted, given the folder of
// that filesystem that the hostPath is. /models of a disk is /var/mnt/nvme/models when the disk is
// mounted at /var/mnt/nvme. On RHCOS, the folder can be below /ostree/deploy/rhcos.
func mountPoint(hostPath, root string) string {
	for hostPath != "/" && path.Base(hostPath) == path.Base(root) {
		hostPath, root = path.Dir(hostPath), path.Dir(root)
	}
	return hostPath
}

// modelDisk is what the node agent found out about the disk of the models.
type modelDisk struct {
	// mounted is false when the models would go to the node's own disk.
	mounted bool
	// message says which disk the hostPath is on.
	message string
}

// findModelDisk tells from the mounts of a container that has the hostPath, or the subPath of it, at
// MountPath whether a disk is mounted at the hostPath on the node, or above it, or whether the hostPath
// is a folder on the node's own disk.
//
// The node's own disk is what is mounted at / or at /var, which can be a partition of its own, and the
// one that the kubelet keeps its files on: a node whose kubelet has no room evicts its Pods.
func findModelDisk(mountInfo, hostPath, subPath string) (modelDisk, error) {
	hostPath = path.Clean(hostPath)
	mounts := parseMounts(mountInfo)
	models, ok := mountAt(mounts, MountPath)
	if !ok {
		return modelDisk{}, fmt.Errorf("nothing is mounted at %s", MountPath)
	}
	at := mountPoint(hostPath, path.Clean("/"+strings.TrimSuffix(models.root, path.Join("/", subPath))))
	if at == "/" || at == "/var" {
		return modelDisk{message: fmt.Sprintf("no disk is mounted at the hostPath %s: it is a folder on the node's own disk, %s at %s", hostPath, models.source, at)}, nil
	}
	// The kubelet mounts this file of every container from its own folder.
	if kubelet, ok := mountAt(mounts, corev1.TerminationMessagePathDefault); ok && kubelet.device == models.device {
		return modelDisk{message: fmt.Sprintf("the hostPath %s is on the disk that the kubelet of the node uses, %s", hostPath, models.source)}, nil
	}
	return modelDisk{mounted: true, message: fmt.Sprintf("The hostPath %s is on %s, mounted at %s", hostPath, models.source, at)}, nil
}

// CheckDisk checks that a disk is mounted for the models at the hostPath, of which the container has the
// subPath at MountPath, and returns the exit code.
func CheckDisk(hostPath, subPath string, out io.Writer) int {
	mountInfo, err := os.ReadFile(mountInfoFile)
	var disk modelDisk
	if err == nil {
		disk, err = findModelDisk(string(mountInfo), hostPath, subPath)
	}
	switch {
	case err != nil:
		fmt.Fprintf(out, "Cannot tell which disk the models go to: %v\n", err)
		return 1
	case !disk.mounted:
		fmt.Fprintf(out, "Not downloading: %s\n", disk.message)
		return notMountedExitCode
	}
	fmt.Fprintln(out, disk.message)
	return 0
}

// agentSpec is what the node agent reads of its own Pod.
type agentSpec struct {
	// hostPath is the folder of the node at MountPath.
	hostPath string
	// image is the image of the agent, which is on its node.
	image string
}

// ownSpec reads the Pod of the node agent, once.
func (c *LocalModelNodeReconciler) ownSpec(ctx context.Context) (*agentSpec, error) {
	if c.agent != nil {
		return c.agent, nil
	}
	pods := &corev1.PodList{}
	if err := c.APIReader.List(ctx, pods, client.InNamespace(constants.SystemNamespace), client.MatchingFields{metav1.ObjectNameField: podName}); err != nil {
		return nil, fmt.Errorf("read the Pod of the node agent: %w", err)
	}
	for i := range pods.Items {
		spec := &pods.Items[i].Spec
		for _, container := range spec.Containers {
			mounted := slices.IndexFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.MountPath == MountPath })
			if mounted < 0 {
				continue
			}
			volume := slices.IndexFunc(spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == container.VolumeMounts[mounted].Name })
			if volume >= 0 && spec.Volumes[volume].HostPath != nil {
				c.agent = &agentSpec{hostPath: spec.Volumes[volume].HostPath.Path, image: container.Image}
				return c.agent, nil
			}
		}
	}
	return nil, fmt.Errorf("the Pod %s/%s of the node agent has no hostPath volume at %s", constants.SystemNamespace, podName, MountPath)
}

// checkModelDisk returns the disk of the models, or nil when the settings do not ask for one.
func (c *LocalModelNodeReconciler) checkModelDisk(ctx context.Context, config *localmodelcache.LocalModelConfig, node string) (*modelDisk, error) {
	c.requireDisk = config.RequireMountedHostPath
	if !c.requireDisk {
		return nil, nil
	}
	agent, err := c.ownSpec(ctx)
	if err != nil {
		return nil, err
	}
	read := c.readMounts
	if read == nil {
		read = func() (string, error) {
			mountInfo, err := os.ReadFile(mountInfoFile)
			return string(mountInfo), err
		}
	}
	mountInfo, err := read()
	if err != nil {
		return nil, err
	}
	disk, err := findModelDisk(mountInfo, agent.hostPath, "")
	if err != nil || !disk.mounted {
		return &disk, err
	}

	// The Pod of a download sees the mounts that the node has when it starts, which is later than what
	// the agent sees.
	nodeJobs, err := listDownloadJobs(ctx, c.Client, client.MatchingLabels{nodeLabel: jobs.LabelValue(node)})
	if err != nil {
		return nil, err
	}
	for i := range nodeJobs {
		job := &nodeJobs[i]
		refused, at := refusedByDiskCheck(job)
		switch {
		case !refused:
		case at.After(c.started):
			c.diskGone = true
		default:
			// The disk was missing before the agent started, and is back.
			if err := c.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
				return nil, fmt.Errorf("delete download Job %s: %w", job.Name, err)
			}
		}
	}
	if c.diskGone {
		return &modelDisk{message: fmt.Sprintf("no disk is mounted at the hostPath %s any more: a download found a folder on the node's own disk there", agent.hostPath)}, nil
	}
	return &disk, nil
}

// refusedByDiskCheck reports whether the init container of a download Job found no disk for the
// models, and when.
func refusedByDiskCheck(job *batchv1.Job) (bool, time.Time) {
	for _, condition := range job.Status.Conditions {
		// addDiskCheck gives the only policy that download Jobs have.
		if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue && condition.Reason == batchv1.JobReasonPodFailurePolicy {
			return true, condition.LastTransitionTime.Time
		}
	}
	return false, time.Time{}
}

// addDiskCheck makes every Pod of a download Job check the disk before it writes. The agent cannot do
// that for them: the disk can go between its check and the start of a Pod, and after a reboot the Job
// starts another Pod by itself. The image is the agent's own, which is on the node.
func addDiskCheck(job *batchv1.Job, agent *agentSpec, download corev1.VolumeMount) {
	// The same folder as the download, and not the whole disk, which the kubelet or the container runtime
	// may label for SELinux. Without the disk, this leaves no more than an empty folder.
	download.ReadOnly = true
	spec := &job.Spec.Template.Spec
	spec.InitContainers = append(spec.InitContainers, corev1.Container{
		Name:                     checkDiskContainer,
		Image:                    agent.image,
		ImagePullPolicy:          corev1.PullIfNotPresent,
		Args:                     []string{CheckDiskCommand, agent.hostPath, download.SubPath},
		VolumeMounts:             []corev1.VolumeMount{download},
		TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr.To(false),
			ReadOnlyRootFilesystem:   ptr.To(true),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		},
	})
	job.Spec.PodFailurePolicy = &batchv1.PodFailurePolicy{Rules: []batchv1.PodFailurePolicyRule{{
		Action: batchv1.PodFailurePolicyActionFailJob,
		OnExitCodes: &batchv1.PodFailurePolicyOnExitCodesRequirement{
			ContainerName: ptr.To(checkDiskContainer),
			Operator:      batchv1.PodFailurePolicyOnExitCodesOpIn,
			Values:        []int32{notMountedExitCode},
		},
	}}}
}

// waitForDisk is what the node agent does while no disk is mounted for the models. It touches no file
// at the hostPath, and keeps what it last reported about the models: they are on the disk that is
// gone, and count again once it is back. Until then, the controller evicts none of them, since
// usageObservedTime is unset.
func (c *LocalModelNodeReconciler) waitForDisk(ctx context.Context, name types.NamespacedName, disk *modelDisk) (ctrl.Result, error) {
	c.Log.Info("The model disk is not mounted: nothing is downloaded to the node until it is", "node", name.Name, "cause", disk.message)
	localModelNode := &v1alpha1.LocalModelNode{}
	if err := c.APIReader.Get(ctx, name, localModelNode); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	stored := localModelNode.Status.DeepCopy()
	c.watches = nil

	// Also those that succeeded: they may have written to the node's own disk, and would vouch for an
	// unfinished download on the disk that comes back.
	deleteErr := c.deleteDownloadJobs(ctx, localModelNode.Name)
	report, usageErr := c.recordUsage(ctx, localModelNode, metav1.Now())
	localModelNode.Status.UsageObservedTime = nil
	localModelNode.Status.MarkModelDiskNotMounted(capitalize(disk.message)+
		". Nothing is downloaded, moved or deleted there until the disk is mounted", localModelNode.Generation)
	c.warnPodsWithoutDisk(localModelNode, report.waiting, disk)
	if err := errors.Join(deleteErr, usageErr, c.updateDiskStatus(ctx, localModelNode, stored)); err != nil {
		return ctrl.Result{}, err
	}

	untilRestart := restartInterval - time.Since(c.started)
	if untilRestart <= 0 && c.Restart != nil {
		c.Log.Info("Restarting the node agent, to see which disks the node has mounted since it started")
		c.Restart()
		return ctrl.Result{}, nil
	}
	return ctrl.Result{RequeueAfter: min(reconcilationFreqency, max(untilRestart, time.Second))}, nil
}

// updateDiskStatus stores the status of a node without its model disk, and records an event when the
// disk went missing.
func (c *LocalModelNodeReconciler) updateDiskStatus(ctx context.Context, localModelNode *v1alpha1.LocalModelNode, stored *v1alpha1.LocalModelNodeStatus) error {
	if equality.Semantic.DeepEqual(stored, &localModelNode.Status) {
		return nil
	}
	if err := c.Status().Update(ctx, localModelNode); err != nil {
		return err
	}
	c.recordDiskChange(localModelNode, stored)
	return nil
}

// recordDiskChange records an event on the LocalModelNode when its model disk went missing or is back.
func (c *LocalModelNodeReconciler) recordDiskChange(localModelNode *v1alpha1.LocalModelNode, stored *v1alpha1.LocalModelNodeStatus) {
	missing, wasMissing := localModelNode.Status.ModelDiskMissing(), stored.ModelDiskMissing()
	condition := localModelNode.Status.GetCondition(v1alpha1.ModelDiskMounted)
	if c.Recorder == nil || missing == wasMissing || condition == nil {
		return
	}
	eventType := corev1.EventTypeNormal
	if missing {
		eventType = corev1.EventTypeWarning
	}
	note := lmcutils.EventNote(condition.Message)
	c.Recorder.Eventf(localModelNode, nil, eventType, condition.Reason, lmcutils.EventAction("CheckDisk", note), "%s", note)
}

// warnPodsWithoutDisk records a Warning event on each Pod on the node that waits for a model, once. The
// kubelet's own events on such a Pod only say that the model's folder is missing.
func (c *LocalModelNodeReconciler) warnPodsWithoutDisk(localModelNode *v1alpha1.LocalModelNode, waiting map[string][]*corev1.Pod, disk *modelDisk) {
	if c.Recorder == nil {
		return
	}
	note := lmcutils.EventNote(fmt.Sprintf("Waits for a model that cannot be downloaded to node %s: %s. The download starts once the disk of the models is mounted.",
		localModelNode.Name, disk.message))
	warned := map[podFolder]string{}
	for _, pods := range waiting {
		for _, pod := range pods {
			key := podFolder{pod: pod.UID}
			if _, done := warned[key]; done {
				continue
			}
			warned[key] = note
			if c.warned[key] != note {
				c.Recorder.Eventf(pod, localModelNode, corev1.EventTypeWarning, v1alpha1.ReasonModelDiskNotMounted, lmcutils.EventAction("Download", note), "%s", note)
			}
		}
	}
	c.warned = warned
}

// deleteDownloadJobs deletes the download Jobs of a node.
func (c *LocalModelNodeReconciler) deleteDownloadJobs(ctx context.Context, node string) error {
	nodeJobs, err := listDownloadJobs(ctx, c.Client, client.MatchingLabels{nodeLabel: jobs.LabelValue(node)})
	if err != nil {
		return err
	}
	var errs []error
	for i := range nodeJobs {
		if !nodeJobs[i].DeletionTimestamp.IsZero() {
			continue
		}
		c.Log.Info("Deleting a download Job, since the model disk is not mounted", "job", nodeJobs[i].Name)
		err := c.Delete(ctx, &nodeJobs[i], client.PropagationPolicy(metav1.DeletePropagationBackground))
		errs = append(errs, client.IgnoreNotFound(err))
	}
	return errors.Join(errs...)
}

// capitalize makes a message a sentence.
func capitalize(message string) string {
	return strings.ToUpper(message[:1]) + message[1:]
}
