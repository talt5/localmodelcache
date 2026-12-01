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

package localmodelcache

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
)

func affinityOf(group string) *corev1.VolumeNodeAffinity {
	return &corev1.VolumeNodeAffinity{Required: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{{
		MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "group", Operator: corev1.NodeSelectorOpIn, Values: []string{group}}},
	}}}}
}

func nodeGroupAt(name, root string) v1alpha1.LocalModelNodeGroup {
	return v1alpha1.LocalModelNodeGroup{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1alpha1.LocalModelNodeGroupSpec{PersistentVolumeSpec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: root}},
			NodeAffinity:           affinityOf(name),
		}},
	}
}

// volumeAt is a volume of a node path, bound to a claim when namespace is set.
func volumeAt(name, nodePath string, affinity *corev1.VolumeNodeAffinity, namespace, claim string) *corev1.PersistentVolume {
	volume := &corev1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: corev1.PersistentVolumeSpec{
			PersistentVolumeSource: corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: nodePath}},
			NodeAffinity:           affinity,
		},
	}
	if namespace != "" {
		volume.Spec.ClaimRef = &corev1.ObjectReference{Namespace: namespace, Name: claim}
	}
	return volume
}

func podMounting(namespace, name, claim string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Spec: corev1.PodSpec{Volumes: []corev1.Volume{{Name: "model", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: claim, ReadOnly: true},
		}}}},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func TestModelsInUse(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))

	gpu, cpu, data := nodeGroupAt("gpu", "/mnt/models"), nodeGroupAt("cpu", "/mnt/models/"), nodeGroupAt("data", "/data")
	groups := []v1alpha1.LocalModelNodeGroup{gpu, cpu, data}
	keys := sets.New("ours", "user", "sub", "cpu", "done", "unbound", "download", "data", "otherns")

	// Volumes are read from the cache and Pods from the API server, so each lives in one of them.
	cached := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		volumeAt("ours", "/mnt/models/models/ours", affinityOf("gpu"), "team-a", "ours-gpu"),
		volumeAt("user", "/mnt/models/models/user", nil, "team-b", "mine"),
		volumeAt("sub", "/mnt/models/models/sub/weights", affinityOf("elsewhere"), "team-b", "sub"),
		volumeAt("cpu", "/mnt/models/models/cpu", affinityOf("cpu"), "team-a", "cpu-cpu"),
		volumeAt("done", "/mnt/models/models/done", affinityOf("gpu"), "team-a", "done-gpu"),
		volumeAt("unbound", "/mnt/models/models/unbound", affinityOf("gpu"), "", ""),
		volumeAt("download", "/mnt/models", affinityOf("gpu"), "localmodelcache-jobs", "download-gpu"),
		volumeAt("data", "/data/models/data", affinityOf("data"), "team-a", "data-data"),
		volumeAt("unknown", "/mnt/models/models/unknown", affinityOf("gpu"), "team-a", "unknown-gpu"),
		// Claims are namespaced: a Pod in another namespace mounts another claim of that name.
		volumeAt("otherns", "/mnt/models/models/otherns", affinityOf("gpu"), "team-c", "otherns"),
	).Build()
	live := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		podMounting("team-a", "serving", "ours-gpu", corev1.PodRunning),
		podMounting("team-b", "starting", "mine", corev1.PodPending),
		podMounting("team-b", "sub", "sub", corev1.PodRunning),
		podMounting("team-a", "cpu", "cpu-cpu", corev1.PodRunning),
		podMounting("team-a", "finished", "done-gpu", corev1.PodSucceeded),
		podMounting("team-a", "failed", "done-gpu", corev1.PodFailed),
		podMounting("localmodelcache-jobs", "download", "download-gpu", corev1.PodRunning),
		podMounting("team-a", "unknown", "unknown-gpu", corev1.PodRunning),
		podMounting("team-a", "other-namespace", "otherns", corev1.PodRunning),
		podMounting("team-a", "data", "data-data", corev1.PodRunning),
	).Build()

	inUse, err := ModelsInUse(t.Context(), cached, live, &gpu, groups, keys)
	require.NoError(t, err)
	require.Equal(t, sets.New("ours", "user", "sub"), inUse,
		"a Pod that has not finished mounts a claim of a volume of the model's folder on the group's nodes")

	inUse, err = ModelsInUse(t.Context(), cached, live, &cpu, groups, keys)
	require.NoError(t, err)
	require.Equal(t, sets.New("user", "sub", "cpu"), inUse, "a volume with the affinity of another group is on that group's nodes")

	inUse, err = ModelsInUse(t.Context(), cached, live, &data, groups, keys)
	require.NoError(t, err)
	require.Equal(t, sets.New("data"), inUse)

	nfs := nodeGroupAt("nfs", "")
	nfs.Spec.PersistentVolumeSpec.PersistentVolumeSource = corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Server: "nfs", Path: "/models"}}
	inUse, err = ModelsInUse(t.Context(), cached, live, &nfs, groups, keys)
	require.NoError(t, err)
	require.Equal(t, keys, inUse, "without a node path nothing can be told apart, so nothing is evicted")

	failing := interceptor.NewClient(live, interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("list failed")
		},
	})
	_, err = ModelsInUse(t.Context(), cached, failing, &gpu, groups, keys)
	require.ErrorContains(t, err, "list failed")
}

func TestNodePath(t *testing.T) {
	require.Equal(t, "/mnt/models", NodePath(corev1.PersistentVolumeSource{Local: &corev1.LocalVolumeSource{Path: "/mnt/models/"}}))
	require.Equal(t, "/var/mnt/models", NodePath(corev1.PersistentVolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/var/mnt//models"}}))
	require.Empty(t, NodePath(corev1.PersistentVolumeSource{NFS: &corev1.NFSVolumeSource{Path: "/models"}}))
}

func TestModelsOnNodes(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	params := &v1alpha1.LocalModelStorageSpec{StorageKey: ptr.To("key")}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: "one"}, Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{ModelName: "a", SourceModelUri: "hf://a", NodeGroup: "gpu"},
			{ModelName: "b", SourceModelUri: "hf://b", NodeGroup: "cpu"},
		}}},
		&v1alpha1.LocalModelNode{ObjectMeta: metav1.ObjectMeta{Name: "two"}, Spec: v1alpha1.LocalModelNodeSpec{LocalModels: []v1alpha1.LocalModelInfo{
			{Namespace: "team", ModelName: "a", SourceModelUri: "hf://a", NodeGroup: "gpu"},
			{ModelName: "c", SourceModelUri: "hf://c", NodeGroup: "gpu", Storage: params},
		}}},
	).Build()
	got, err := ModelsOnNodes(t.Context(), reader, "gpu")
	require.NoError(t, err)
	require.Equal(t, sets.New(v1alpha1.GetStorageKey("hf://a", nil), v1alpha1.GetStorageKey("hf://c", params)), got,
		"the models that the LocalModelNodes list for the group, by folder")
}
