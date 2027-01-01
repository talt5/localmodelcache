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
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func TestNextUsage(t *testing.T) {
	earlier := metav1.NewTime(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC))
	now := metav1.NewTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	previous := []v1alpha1.ModelUsage{
		{StorageKey: "running", Pods: 1, UseCount: 3, LastUsedTime: &earlier},
		{StorageKey: "stopping", Pods: 2, UseCount: 1},
		{StorageKey: "idle", UseCount: 2, LastUsedTime: &earlier},
		{StorageKey: "gone", UseCount: 5, LastUsedTime: &earlier},
		{StorageKey: "gone-while-used", Pods: 1, UseCount: 1},
		{StorageKey: "idle-before", UseCount: 4, LastUsedTime: &earlier},
	}
	pods := map[string]int32{"running": 2, "starting": 1, "idle-before": 1, "elsewhere": 1}
	pending := map[string]int32{"running": 1, "starting": 1}
	onNode := sets.New("running", "stopping", "idle", "starting", "idle-before")

	require.Equal(t, []v1alpha1.ModelUsage{
		// A model that is off the node is reported while Pods use it, so that it comes back.
		{StorageKey: "elsewhere", Pods: 1, UseCount: 1},
		{StorageKey: "idle", UseCount: 2, LastUsedTime: &earlier},
		{StorageKey: "idle-before", Pods: 1, UseCount: 5, LastUsedTime: &earlier},
		{StorageKey: "running", Pods: 2, PendingPods: 1, UseCount: 3, LastUsedTime: &earlier},
		{StorageKey: "starting", Pods: 1, PendingPods: 1, UseCount: 1},
		{StorageKey: "stopping", UseCount: 1, LastUsedTime: &now},
	}, nextUsage(previous, pods, pending, onNode, true, now))
	require.Empty(t, nextUsage(nil, nil, nil, onNode, true, now))

	// While a claim cannot be read, its Pod may use any model: no count drops, but new uses count.
	require.Equal(t, []v1alpha1.ModelUsage{
		{StorageKey: "idle", UseCount: 1, LastUsedTime: &earlier},
		{StorageKey: "new", Pods: 1, PendingPods: 1, UseCount: 1},
		{StorageKey: "used", Pods: 2, PendingPods: 1, UseCount: 3},
	}, nextUsage([]v1alpha1.ModelUsage{
		{StorageKey: "used", Pods: 2, PendingPods: 1, UseCount: 3},
		{StorageKey: "idle", UseCount: 1, LastUsedTime: &earlier},
	}, map[string]int32{"used": 1, "new": 1}, map[string]int32{"new": 1}, sets.New("used", "idle"), false, now))
}

func TestNextFound(t *testing.T) {
	now := metav1.NewTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	minutesAgo := func(minutes int) metav1.Time { return metav1.NewTime(now.Add(-time.Duration(minutes) * time.Minute)) }
	previous := []v1alpha1.FoundModel{
		{StorageKey: "recent", FoundTime: minutesAgo(3)},
		{StorageKey: "expired", FoundTime: minutesAgo(11)},
		{StorageKey: "used-long", FoundTime: minutesAgo(30)},
		{StorageKey: "adopted", FoundTime: minutesAgo(1)},
	}
	unlisted := sets.New("recent", "expired", "used-long", "used-new", "evicted")
	inUse := sets.New("used-long", "used-new")

	require.Equal(t, []v1alpha1.FoundModel{
		{StorageKey: "recent", FoundTime: minutesAgo(3)},
		{StorageKey: "used-long", FoundTime: minutesAgo(30)},
		{StorageKey: "used-new", FoundTime: now},
	}, nextFound(previous, unlisted, inUse, false, now), "an evicted folder is not found, nor one past the grace period that no Pod uses")

	require.Equal(t, []v1alpha1.FoundModel{
		{StorageKey: "evicted", FoundTime: now},
		{StorageKey: "expired", FoundTime: minutesAgo(11)},
		{StorageKey: "recent", FoundTime: minutesAgo(3)},
		{StorageKey: "used-long", FoundTime: minutesAgo(30)},
		{StorageKey: "used-new", FoundTime: now},
	}, nextFound(previous, unlisted, inUse, true, now), "on a new LocalModelNode, every folder that the spec does not list is found")
}

// The controller takes the agent off a node that left its groups once it reports no models there.
func TestWithUndeleted(t *testing.T) {
	root := t.TempDir()
	previousHelper := fsHelper
	fsHelper = NewFileSystemHelper(filepath.Join(root, "models"))
	t.Cleanup(func() { fsHelper = previousHelper })
	listed := v1alpha1.LocalModelInfo{ModelName: "listed", SourceModelUri: "hf://org/listed"}
	for _, folder := range []string{"models/kept", "models/undeleted", "models/" + listed.StorageKey(), stagingFolder + "/" + removedModel("halfway"), stagingFolder + "/gone"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, folder), 0o750))
	}
	at := metav1.NewTime(time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC))
	found := func(keys ...string) []v1alpha1.FoundModel {
		models := make([]v1alpha1.FoundModel, 0, len(keys))
		for _, key := range keys {
			models = append(models, v1alpha1.FoundModel{StorageKey: key, FoundTime: at})
		}
		return models
	}
	localModelNode := &v1alpha1.LocalModelNode{
		Spec:   v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{listed}},
		Status: v1alpha1.LocalModelNodeStatus{FoundModels: found("kept")},
	}
	require.Equal(t, found("halfway", "kept", "undeleted"),
		withUndeleted(localModelNode, found("undeleted", "kept", "halfway", "gone", listed.StorageKey())),
		"not a folder that is gone, even if its download runs, nor one that the controller took back")
}

func TestNeverReported(t *testing.T) {
	now := metav1.Now()
	used := []v1alpha1.ModelUsage{{StorageKey: "used", Pods: 1}}
	diskMissing := v1alpha1.LocalModelNodeStatus{ModelUsage: used}
	diskMissing.MarkModelDiskNotMounted("no disk", 1)
	hadModels := *diskMissing.DeepCopy()
	hadModels.ModelStatus = map[string]v1alpha1.ModelStatus{"model": v1alpha1.ModelDownloaded}
	for name, test := range map[string]struct {
		status v1alpha1.LocalModelNodeStatus
		want   bool
	}{
		"no status":                           {want: true},
		"the node had no models":              {status: v1alpha1.LocalModelNodeStatus{UsageObservedTime: &now}},
		"it could not read the claims of all": {status: v1alpha1.LocalModelNodeStatus{ModelUsage: used}},
		"found models":                        {status: v1alpha1.LocalModelNodeStatus{FoundModels: []v1alpha1.FoundModel{{StorageKey: "found"}}}},
		"only a missing disk":                 {status: diskMissing, want: true},
		"a disk that went missing":            {status: hadModels},
	} {
		if got := neverReported(&test.status); got != test.want {
			t.Errorf("%s: neverReported() = %v, want %v", name, got, test.want)
		}
	}
}

func TestNextCheck(t *testing.T) {
	// The envtest specs set another interval through the ConfigMap.
	previous := reconcilationFreqency
	reconcilationFreqency = time.Minute
	t.Cleanup(func() { reconcilationFreqency = previous })
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	found := func(ago time.Duration) v1alpha1.FoundModel {
		return v1alpha1.FoundModel{StorageKey: ago.String(), FoundTime: metav1.NewTime(now.Add(-ago))}
	}
	require.Equal(t, reconcilationFreqency, nextCheck(nil, now))
	require.Equal(t, reconcilationFreqency, nextCheck([]v1alpha1.FoundModel{found(time.Minute)}, now), "a grace period that ends later")
	require.Equal(t, 30*time.Second, nextCheck([]v1alpha1.FoundModel{
		found(time.Minute), found(foundModelGracePeriod - 30*time.Second), found(foundModelGracePeriod - 40*time.Second),
	}, now), "the first grace period to end")
	require.Equal(t, reconcilationFreqency, nextCheck([]v1alpha1.FoundModel{found(2 * foundModelGracePeriod)}, now),
		"a folder that a Pod keeps after its grace period")
}

// One claim that the node agent cannot read leaves its report incomplete, but stops nothing else.
func TestRecordUsageWithAClaimItCannotRead(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	previousNode := nodeName
	nodeName = "probe-node"
	t.Cleanup(func() { nodeName = previousNode })
	group := &v1alpha1.LocalModelNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec: v1alpha1.LocalModelNodeGroupSpec{PersistentVolumeSpec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/models"}},
		}},
	}
	pod := func(name, claim string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)},
			Spec: corev1.PodSpec{NodeName: "probe-node", Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim},
			}}}},
			Status: corev1.PodStatus{Phase: corev1.PodRunning},
		}
	}
	readable := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "readable"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "readable"}}
	volume := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "readable"}, Spec: corev1.PersistentVolumeSpec{
		PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/mnt/models/models/new"}},
	}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(group, pod("new", "readable"), pod("old", "restricted"), readable, volume).Build()
	apiReader := interceptor.NewClient(cl, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if key.Name == "restricted" {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, key.Name, errors.New("denied"))
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: apiReader}
	observed := metav1.Now()
	localModelNode := &v1alpha1.LocalModelNode{Status: v1alpha1.LocalModelNodeStatus{
		ModelUsage:        []v1alpha1.ModelUsage{{StorageKey: "old", Pods: 1, UseCount: 1}},
		UsageObservedTime: &observed,
	}}

	report, err := reconciler.recordUsage(t.Context(), localModelNode, metav1.Now())
	require.ErrorContains(t, err, "restricted", "the error is logged and retried")
	require.False(t, report.complete)
	require.True(t, report.mayBeInUse("anything"), "while the report is incomplete, any folder may be in use")
	require.Equal(t, []v1alpha1.ModelUsage{
		{StorageKey: "new", Pods: 1, UseCount: 1},
		{StorageKey: "old", Pods: 1, UseCount: 1},
	}, localModelNode.Status.ModelUsage, "the model it can see is reported, and the one it cannot is kept")
	require.Nil(t, localModelNode.Status.UsageObservedTime, "the controller evicts nothing from the node meanwhile")
}

// The Pods that wait for a model are those on the node that have not started and are not being
// deleted.
func TestRecordUsageWaitingPods(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	previousNode := nodeName
	nodeName = "probe-node"
	t.Cleanup(func() { nodeName = previousNode })
	group := &v1alpha1.LocalModelNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: "gpu"},
		Spec: v1alpha1.LocalModelNodeGroupSpec{PersistentVolumeSpec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/models"}},
		}},
	}
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "qwen3-gpu"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "qwen3"}}
	volume := &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "qwen3"}, Spec: corev1.PersistentVolumeSpec{
		PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/mnt/models/models/qwen3"}},
	}}
	pod := func(name, node string, phase corev1.PodPhase, deleting bool) *corev1.Pod {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)},
			Spec: corev1.PodSpec{NodeName: node, Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "qwen3-gpu"},
			}}}},
			Status: corev1.PodStatus{Phase: phase},
		}
		if deleting {
			pod.DeletionTimestamp = ptr.To(metav1.Now())
			pod.Finalizers = []string{"hold"}
		}
		return pod
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(group, claim, volume,
		pod("pending", "probe-node", corev1.PodPending, false),
		pod("no-phase-yet", "probe-node", "", false),
		pod("running", "probe-node", corev1.PodRunning, false),
		pod("deleting", "probe-node", corev1.PodPending, true),
		pod("elsewhere", "another-node", corev1.PodPending, false),
	).Build()
	reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: cl}

	report, err := reconciler.recordUsage(t.Context(), &v1alpha1.LocalModelNode{}, metav1.Now())
	require.NoError(t, err)
	names := make([]string, 0, len(report.waiting["qwen3"]))
	for _, waiting := range report.waiting["qwen3"] {
		names = append(names, waiting.Name)
	}
	require.ElementsMatch(t, []string{"pending", "no-phase-yet"}, names)
	require.Len(t, report.waiting, 1)
}

// Deleting a node group restarts the node agent, which then finds the models that Pods still use
// without the path of the group.
func TestRecordUsageWithoutTheNodeGroup(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	previousNode := nodeName
	nodeName = "probe-node"
	t.Cleanup(func() { nodeName = previousNode })
	model := v1alpha1.LocalModelInfo{ModelName: "qwen3", SourceModelUri: "hf://Qwen/Qwen3-0.6B"}
	nodePaths := map[string]string{
		"listed":   "/data/" + v1alpha1.GetStorageSubPath(model.SourceModelUri, nil),
		"inside":   "/data/" + v1alpha1.GetStorageSubPath(model.SourceModelUri, nil) + "/adapters",
		"reported": "/data/models/reported",
		"other":    "/data/models/other",
	}
	objects := make([]client.Object, 0, 3*len(nodePaths))
	for name, nodePath := range nodePaths {
		objects = append(objects,
			&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{
				PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: nodePath}},
			}},
			&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: name}},
			&corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: name, UID: types.UID("uid-" + name)},
				Spec: corev1.PodSpec{NodeName: "probe-node", Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: name},
				}}}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			})
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	reconciler := &LocalModelNodeReconciler{Client: cl, APIReader: cl}
	localModelNode := &v1alpha1.LocalModelNode{
		Spec:   v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{model}},
		Status: v1alpha1.LocalModelNodeStatus{ModelUsage: []v1alpha1.ModelUsage{{StorageKey: "reported", Pods: 1, UseCount: 1}}},
	}

	report, err := reconciler.recordUsage(t.Context(), localModelNode, metav1.Now())
	require.NoError(t, err)
	require.True(t, report.complete)
	require.ElementsMatch(t, []string{model.StorageKey(), "reported"}, sets.List(report.inUse))
}

func TestStripPod(t *testing.T) {
	deleted := metav1.Now()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "vllm", Namespace: "team", UID: "uid", ResourceVersion: "7", DeletionTimestamp: &deleted,
			Labels: map[string]string{"app": "vllm"}, Annotations: map[string]string{"big": "value"},
		},
		Spec: corev1.PodSpec{
			NodeName:   "worker",
			Containers: []corev1.Container{{Name: "vllm", Image: "vllm/vllm-openai"}},
			Volumes: []corev1.Volume{
				{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "qwen3-gpu", ReadOnly: true}}},
				{Name: "scratch", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending, Message: "waiting"},
	}
	stripped, err := StripPod(pod)
	require.NoError(t, err)
	require.Equal(t, &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "vllm", Namespace: "team", UID: "uid", ResourceVersion: "7", DeletionTimestamp: &deleted},
		Spec: corev1.PodSpec{NodeName: "worker", Volumes: []corev1.Volume{
			{Name: "model", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "qwen3-gpu", ReadOnly: true}}},
		}},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}, stripped)

	other, err := StripPod("not a Pod")
	require.NoError(t, err)
	require.Equal(t, "not a Pod", other)
}

func TestPodUseChangedPredicate(t *testing.T) {
	pod := func(phase corev1.PodPhase, claims bool) *corev1.Pod {
		pod := &corev1.Pod{Spec: corev1.PodSpec{NodeName: "worker"}, Status: corev1.PodStatus{Phase: phase}}
		if claims {
			pod.Spec.Volumes = []corev1.Volume{{VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}}}
		}
		return pod
	}
	predicate := podUseChangedPredicate()
	require.True(t, predicate.Create(event.CreateEvent{Object: pod(corev1.PodPending, true)}))
	require.False(t, predicate.Create(event.CreateEvent{Object: pod(corev1.PodPending, false)}), "a Pod without claims uses no model")
	require.True(t, predicate.Delete(event.DeleteEvent{Object: pod(corev1.PodRunning, true)}))
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: pod(corev1.PodRunning, true), ObjectNew: pod(corev1.PodSucceeded, true)}))
	require.True(t, predicate.Update(event.UpdateEvent{ObjectOld: pod(corev1.PodPending, true), ObjectNew: pod(corev1.PodRunning, true)}),
		"a Pod that starts no longer waits")
	require.False(t, predicate.Update(event.UpdateEvent{ObjectOld: pod(corev1.PodRunning, true), ObjectNew: pod(corev1.PodRunning, true)}),
		"a running Pod that changes otherwise uses the same models")
	require.False(t, predicate.Generic(event.GenericEvent{Object: pod(corev1.PodPending, true)}))
}
