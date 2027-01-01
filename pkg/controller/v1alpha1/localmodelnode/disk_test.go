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
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/localmodelcache"
)

// mountsOf returns the mountinfo of a container on a node whose root is /dev/sda4, 8:4, and that has
// these mounts, each on top of the one before.
func mountsOf(mounts ...string) string {
	lines := []string{
		"600 500 0:300 / ro,relatime master:200 - overlay ro,lowerdir=/var/lib/containers/storage/overlay/l/A",
		"601 600 0:301 / /proc rw,nosuid - proc rw",
		"602 600 0:302 / /dev rw,nosuid - tmpfs rw",
	}
	kubelet := "603 602 8:4 /ostree/deploy/rhcos/var/lib/kubelet/pods/uid/containers/manager/1a2b /dev/termination-log rw,relatime - xfs /dev/sda4 rw"
	parent := 600
	for i, mount := range mounts {
		if strings.Contains(mount, corev1.TerminationMessagePathDefault) {
			kubelet = "603 602 " + mount
			continue
		}
		lines = append(lines, fmt.Sprintf("%d %d %s", 700+i, parent, mount))
		parent = 700 + i
	}
	return strings.Join(append(lines, kubelet), "\n") + "\n"
}

func TestFindModelDisk(t *testing.T) {
	tests := map[string]struct {
		hostPath string
		subPath  string
		mounts   []string
		mounted  bool
		message  string
	}{
		"a disk at the hostPath": {
			mounts:  []string{"259:1 / /mnt/models rw,relatime master:30 - xfs /dev/nvme0n1p1 rw,seclabel"},
			mounted: true, message: "The hostPath /var/mnt/models is on /dev/nvme0n1p1, mounted at /var/mnt/models",
		},
		"a folder of a disk that is mounted above the hostPath": {
			hostPath: "/var/mnt/nvme/llm/models",
			mounts:   []string{"259:1 /llm/models /mnt/models rw - xfs /dev/nvme0n1p1 rw"},
			mounted:  true, message: "The hostPath /var/mnt/nvme/llm/models is on /dev/nvme0n1p1, mounted at /var/mnt/nvme",
		},
		"a partition of its own on the disk of the node": {
			mounts:  []string{"8:5 / /mnt/models rw - xfs /dev/sda5 rw"},
			mounted: true, message: "The hostPath /var/mnt/models is on /dev/sda5, mounted at /var/mnt/models",
		},
		"a symbolic link to a folder of a disk": {
			mounts:  []string{"259:1 /cache/models /mnt/models rw - xfs /dev/nvme0n1p1 rw"},
			mounted: true, message: "The hostPath /var/mnt/models is on /dev/nvme0n1p1, mounted at /var/mnt",
		},
		"no disk on RHCOS": {
			mounts:  []string{"8:4 /ostree/deploy/rhcos/var/mnt/models /mnt/models rw - xfs /dev/sda4 rw"},
			message: "no disk is mounted at the hostPath /var/mnt/models: it is a folder on the node's own disk, /dev/sda4 at /",
		},
		"no disk on a node with one partition": {
			hostPath: "/mnt/models/",
			mounts:   []string{"8:4 /mnt/models /mnt/models rw - ext4 /dev/sda4 rw"},
			message:  "no disk is mounted at the hostPath /mnt/models: it is a folder on the node's own disk, /dev/sda4 at /",
		},
		"no disk where /var is a partition": {
			mounts:  []string{"8:5 /mnt/models /mnt/models rw - xfs /dev/sda5 rw"},
			message: "no disk is mounted at the hostPath /var/mnt/models: it is a folder on the node's own disk, /dev/sda5 at /var",
		},
		"no disk where the kubelet has a disk of its own": {
			mounts: []string{
				"8:4 /ostree/deploy/rhcos/var/mnt/models /mnt/models rw - xfs /dev/sda4 rw",
				"8:16 /pods/uid/containers/manager/1a2b /dev/termination-log rw - xfs /dev/sdb rw",
			},
			message: "no disk is mounted at the hostPath /var/mnt/models: it is a folder on the node's own disk, /dev/sda4 at /",
		},
		"another folder of the disk of the node, mounted at the hostPath": {
			mounts:  []string{"8:4 /ostree/deploy/rhcos/var/data/llm /mnt/models rw - xfs /dev/sda4 rw"},
			message: "the hostPath /var/mnt/models is on the disk that the kubelet of the node uses, /dev/sda4",
		},
		"a disk that the node mounted after the container started": {
			mounts: []string{
				"8:4 /ostree/deploy/rhcos/var/mnt/models /mnt/models rw master:1 - xfs /dev/sda4 rw",
				"259:1 / /mnt/models rw master:31 - xfs /dev/nvme0n1p1 rw",
			},
			mounted: true, message: "The hostPath /var/mnt/models is on /dev/nvme0n1p1, mounted at /var/mnt/models",
		},
		"a download to a disk": {
			subPath: ".partial/1a2b",
			mounts:  []string{"259:1 /.partial/1a2b /mnt/models ro - xfs /dev/nvme0n1p1 rw"},
			mounted: true, message: "The hostPath /var/mnt/models is on /dev/nvme0n1p1, mounted at /var/mnt/models",
		},
		"a download to a disk that is mounted above the hostPath": {
			hostPath: "/var/mnt/nvme/models", subPath: ".partial/1a2b",
			mounts:  []string{"259:1 /models/.partial/1a2b /mnt/models ro - xfs /dev/nvme0n1p1 rw"},
			mounted: true, message: "The hostPath /var/mnt/nvme/models is on /dev/nvme0n1p1, mounted at /var/mnt/nvme",
		},
		"a download without a disk": {
			subPath: ".partial/1a2b",
			mounts:  []string{"8:4 /ostree/deploy/rhcos/var/mnt/models/.partial/1a2b /mnt/models ro - xfs /dev/sda4 rw"},
			message: "no disk is mounted at the hostPath /var/mnt/models: it is a folder on the node's own disk, /dev/sda4 at /",
		},
		"a path with a space": {
			hostPath: "/var/mnt/my models",
			mounts:   []string{`8:4 /ostree/deploy/rhcos/var/mnt/my\040models /mnt/models rw - xfs /dev/sda4 rw`},
			message:  "no disk is mounted at the hostPath /var/mnt/my models: it is a folder on the node's own disk, /dev/sda4 at /",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			hostPath := test.hostPath
			if hostPath == "" {
				hostPath = "/var/mnt/models"
			}
			disk, err := findModelDisk(mountsOf(test.mounts...), hostPath, test.subPath)
			require.NoError(t, err)
			require.Equal(t, modelDisk{mounted: test.mounted, message: test.message}, disk)
		})
	}

	_, err := findModelDisk(mountsOf(), "/var/mnt/models", "")
	require.ErrorContains(t, err, "nothing is mounted at /mnt/models")
}

func TestCheckDiskCannotTellOutsideAContainer(t *testing.T) {
	out := &bytes.Buffer{}
	require.Equal(t, 1, CheckDisk("/var/mnt/models", ".partial/1a2b", out))
	require.Contains(t, out.String(), "Cannot tell which disk the models go to: ")
}

// diskAgent returns a node agent, which started an hour ago, with a fake client.
func diskAgent(t *testing.T, mounts string, objects ...client.Object) (*LocalModelNodeReconciler, client.Client, *eventCapture) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme, batchv1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	name := func(object client.Object) []string { return []string{object.GetName()} }
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithStatusSubresource(&v1alpha1.LocalModelNode{}).WithIndex(&corev1.Pod{}, metav1.ObjectNameField, name).Build()
	recorder := &eventCapture{}
	jobsBefore, podBefore, nodeBefore := jobNamespace, podName, nodeName
	jobNamespace, podName, nodeName = "localmodelcache-jobs", "agent", "worker"
	t.Cleanup(func() { jobNamespace, podName, nodeName = jobsBefore, podBefore, nodeBefore })
	return &LocalModelNodeReconciler{
		Client: cl, APIReader: cl, Log: logr.Discard(), Scheme: scheme, Recorder: recorder,
		started:    time.Now().Add(-time.Hour),
		readMounts: func() (string, error) { return mounts, nil },
	}, cl, recorder
}

func agentPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: constants.SystemNamespace, Name: "agent"},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "proxy", Image: "proxy"},
				{Name: "manager", Image: "registry.example/node-agent:v1", VolumeMounts: []corev1.VolumeMount{{Name: "models", MountPath: MountPath}}},
			},
			Volumes: []corev1.Volume{
				{Name: "token"},
				{Name: "models", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/mnt/models"}}},
			},
		},
	}
}

func downloadJob(name string, conditions ...batchv1.JobCondition) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "localmodelcache-jobs", Name: name, Labels: map[string]string{nodeLabel: "worker"}},
		Status:     batchv1.JobStatus{Conditions: conditions},
	}
}

func jobNames(t *testing.T, cl client.Client) []string {
	t.Helper()
	list := &batchv1.JobList{}
	require.NoError(t, cl.List(t.Context(), list))
	names := make([]string, 0, len(list.Items))
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	return names
}

const (
	mountsWithDisk    = "259:1 / /mnt/models rw - xfs /dev/nvme0n1p1 rw"
	mountsWithoutDisk = "8:4 /ostree/deploy/rhcos/var/mnt/models /mnt/models rw - xfs /dev/sda4 rw"
)

func TestCheckModelDisk(t *testing.T) {
	refused := func(name string, at time.Time) *batchv1.Job {
		return downloadJob(name, batchv1.JobCondition{
			Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonPodFailurePolicy, LastTransitionTime: metav1.NewTime(at),
		})
	}
	failed := downloadJob("failed", batchv1.JobCondition{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: batchv1.JobReasonBackoffLimitExceeded, LastTransitionTime: metav1.Now()})
	required := &localmodelcache.LocalModelConfig{RequireMountedHostPath: true}

	t.Run("not required", func(t *testing.T) {
		agent, _, _ := diskAgent(t, mountsOf(mountsWithoutDisk))
		disk, err := agent.checkModelDisk(t.Context(), &localmodelcache.LocalModelConfig{}, "worker")
		require.NoError(t, err)
		require.Nil(t, disk)
		require.False(t, agent.requireDisk)
	})
	t.Run("without a disk", func(t *testing.T) {
		agent, _, _ := diskAgent(t, mountsOf(mountsWithoutDisk), agentPod())
		disk, err := agent.checkModelDisk(t.Context(), required, "worker")
		require.NoError(t, err)
		require.False(t, disk.mounted)
		require.Equal(t, &agentSpec{hostPath: "/var/mnt/models", image: "registry.example/node-agent:v1"}, agent.agent)
	})
	t.Run("a download that found no disk before the agent started", func(t *testing.T) {
		agent, cl, _ := diskAgent(t, mountsOf(mountsWithDisk), agentPod(), failed.DeepCopy(), refused("refused", time.Now().Add(-2*time.Hour)))
		disk, err := agent.checkModelDisk(t.Context(), required, "worker")
		require.NoError(t, err)
		require.True(t, disk.mounted)
		require.Equal(t, []string{"failed"}, jobNames(t, cl), "the disk is back, so its download starts again")
	})
	t.Run("a download that finds no disk while the agent still sees one", func(t *testing.T) {
		job := refused("refused", time.Now())
		agent, cl, _ := diskAgent(t, mountsOf(mountsWithDisk), agentPod(), job)
		for range 2 {
			disk, err := agent.checkModelDisk(t.Context(), required, "worker")
			require.NoError(t, err)
			require.False(t, disk.mounted)
			require.Contains(t, disk.message, "no disk is mounted at the hostPath /var/mnt/models any more")
			require.NoError(t, client.IgnoreNotFound(cl.Delete(t.Context(), job)))
		}
	})
	t.Run("without its own Pod", func(t *testing.T) {
		agent, _, _ := diskAgent(t, mountsOf(mountsWithDisk))
		_, err := agent.checkModelDisk(t.Context(), required, "worker")
		require.ErrorContains(t, err, "has no hostPath volume at /mnt/models")
	})
}

func TestWaitForDisk(t *testing.T) {
	const uri = "hf://org/model"
	key := v1alpha1.GetStorageKey(uri, nil)
	lastSeen := v1alpha1.LocalModelNodeStatus{
		ModelStatus:       map[string]v1alpha1.ModelStatus{"model": v1alpha1.ModelDownloaded},
		UsageObservedTime: &metav1.Time{Time: time.Now().Add(-time.Hour).Truncate(time.Second)},
		FoundModels:       []v1alpha1.FoundModel{{StorageKey: "found", FoundTime: metav1.NewTime(time.Now().Truncate(time.Second))}},
	}
	node := &v1alpha1.LocalModelNode{
		ObjectMeta: metav1.ObjectMeta{Name: "worker", Generation: 3},
		Spec:       v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{{ModelName: "model", SourceModelUri: uri}}},
		Status:     lastSeen,
	}
	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "model-gpu"},
		Spec:       corev1.PersistentVolumeClaimSpec{VolumeName: "volume"},
	}
	volume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "volume"},
		Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
			HostPath: &corev1.HostPathVolumeSource{Path: "/var/mnt/models/models/" + key},
		}},
	}
	waiting := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "vllm", UID: "vllm"},
		Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "model-gpu"},
		}}}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	agent, cl, recorder := diskAgent(t, "", node, claim, volume, waiting,
		downloadJob("running"), downloadJob("done", batchv1.JobCondition{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}))
	agent.started = time.Now()
	restarts := 0
	agent.Restart = func() { restarts++ }
	disk := &modelDisk{message: "no disk is mounted at the hostPath /var/mnt/models"}
	get := func() *v1alpha1.LocalModelNode {
		current := &v1alpha1.LocalModelNode{}
		require.NoError(t, cl.Get(t.Context(), types.NamespacedName{Name: "worker"}, current))
		return current
	}

	result, err := agent.waitForDisk(t.Context(), types.NamespacedName{Name: "worker"}, disk)
	require.NoError(t, err)
	require.Equal(t, reconcilationFreqency, result.RequeueAfter)
	require.Empty(t, jobNames(t, cl), "they would write to the node's own disk, or vouch for what is on the other")
	first := get()
	require.Equal(t, lastSeen.ModelStatus, first.Status.ModelStatus, "the model is on the disk that is missing")
	require.Len(t, first.Status.FoundModels, 1)
	require.Nil(t, first.Status.UsageObservedTime, "so that the controller evicts nothing")
	require.Equal(t, int32(1), first.Status.ModelUsage[0].PendingPods)
	condition := first.Status.GetCondition(v1alpha1.ModelDiskMounted)
	require.Equal(t, metav1.ConditionFalse, condition.Status)
	require.Equal(t, v1alpha1.ReasonModelDiskNotMounted, condition.Reason)
	require.Equal(t, int64(3), condition.ObservedGeneration)
	require.Equal(t, "No disk is mounted at the hostPath /var/mnt/models. Nothing is downloaded, moved or deleted there until the disk is mounted", condition.Message)
	events := recorder.take()
	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, corev1.EventTypeWarning, event.eventType)
		require.Equal(t, v1alpha1.ReasonModelDiskNotMounted, event.reason)
	}
	require.Equal(t, "vllm", events[0].regarding.(*corev1.Pod).Name)
	require.Contains(t, events[0].note, "cannot be downloaded to node worker: no disk is mounted at the hostPath /var/mnt/models")
	require.Equal(t, "worker", events[1].regarding.(*v1alpha1.LocalModelNode).Name)

	_, err = agent.waitForDisk(t.Context(), types.NamespacedName{Name: "worker"}, disk)
	require.NoError(t, err)
	require.Equal(t, first.ResourceVersion, get().ResourceVersion, "nothing changed, so nothing is written")
	require.Empty(t, recorder.take())
	require.Zero(t, restarts)

	agent.started = time.Now().Add(20*time.Second - restartInterval)
	result, err = agent.waitForDisk(t.Context(), types.NamespacedName{Name: "worker"}, disk)
	require.NoError(t, err)
	require.InDelta(t, 20, result.RequeueAfter.Seconds(), 2, "it looks again when it is time to restart")
	require.Zero(t, restarts)
	agent.started = time.Now().Add(-restartInterval)
	_, err = agent.waitForDisk(t.Context(), types.NamespacedName{Name: "worker"}, disk)
	require.NoError(t, err)
	require.Equal(t, 1, restarts, "its container keeps the mounts it started with")
}
