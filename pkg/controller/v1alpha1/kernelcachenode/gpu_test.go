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

package kernelcachenode

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
)

func writeGPU(t *testing.T, root, id, model string) {
	t.Helper()
	folder := filepath.Join(root, "gpus", id)
	require.NoError(t, os.MkdirAll(folder, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(folder, "information"), []byte("Model: \t\t "+model+"\nGPU Excluded:\t No\n"), 0o600))
}

// The agent reports the GPUs of its node and prepares only the caches that were made for them.
// After a boot it looks again until the driver is there.
func TestAgentPreparesOnlyTheCachesOfItsGPU(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	const nodeName = "gpu-node-1"
	objects := make([]client.Object, 0, 8)
	objects = append(objects,
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"pool": "gpu"}},
			Status: corev1.NodeStatus{
				Capacity:   corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data:       map[string]string{"kernelcache": `{"enabled": true, "defaultNodeGroup": "gpu-workers", "reconcileIntervalSeconds": 300}`},
		},
		&v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "gpu-workers"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"pool": "gpu"}}},
		&v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}},
	)
	for name, model := range map[string]string{"t4": "Tesla T4", "l4": "NVIDIA L4", "slice": "Tesla T4 MIG 1g.10gb", "unnamed": ""} {
		objects = append(objects, &v1alpha1.KernelCache{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"},
			Spec:       v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{GPUModel: model}},
		})
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.KernelCacheNode{}).Build()
	root := filepath.Join(t.TempDir(), "nvidia")
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient, NodeName: nodeName, DriverRoot: root}
	reconcile := func() (time.Duration, *v1alpha1.KernelCacheNode, []string) {
		t.Helper()
		result, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: nodeName}})
		require.NoError(t, err)
		node := &v1alpha1.KernelCacheNode{}
		require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: nodeName}, node))
		caches := make([]string, 0, len(node.Status.CacheStatus))
		for name := range node.Status.CacheStatus {
			caches = append(caches, name)
		}
		return result.RequeueAfter, node, caches
	}

	interval, node, _ := reconcile()
	require.Empty(t, node.Status.GPUModels)
	require.Equal(t, gpuDriverRetryInterval, interval, "the node offers a GPU and has no driver yet")

	writeGPU(t, root, "0000:00:04.0", "Tesla T4")
	interval, node, caches := reconcile()
	require.Equal(t, []string{"Tesla T4"}, node.Status.GPUModels)
	require.ElementsMatch(t, []string{"team/t4", "team/slice"}, caches)
	require.Equal(t, 5*time.Minute, interval)

	// Nobody can tell which of the two a Pod gets.
	writeGPU(t, root, "0000:00:05.0", "NVIDIA L4")
	_, node, caches = reconcile()
	require.Equal(t, []string{"NVIDIA L4", "Tesla T4"}, node.Status.GPUModels)
	require.Empty(t, caches)
}

// A node without an NVIDIA GPU reports its CPU model and prepares only the caches that were made
// on it: compiled CPU kernels crash on a CPU that lacks one of their instructions.
func TestAgentPreparesOnlyTheCachesOfItsCPU(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, batchv1.AddToScheme(scheme))
	const nodeName = "cpu-node-1"
	objects := make([]client.Object, 0, 8)
	objects = append(objects,
		&corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName, Labels: map[string]string{"pool": "cpu"}},
			Status:     corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}},
		},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data:       map[string]string{"kernelcache": `{"enabled": true, "defaultNodeGroup": "cpu-workers", "reconcileIntervalSeconds": 300}`},
		},
		&v1alpha1.KernelCacheNodeGroup{ObjectMeta: metav1.ObjectMeta{Name: "cpu-workers"}, Spec: v1alpha1.KernelCacheNodeGroupSpec{NodeSelector: map[string]string{"pool": "cpu"}}},
		&v1alpha1.KernelCacheNode{ObjectMeta: metav1.ObjectMeta{Name: nodeName}},
	)
	for name, artifact := range map[string]v1alpha1.KernelCacheArtifact{
		"epyc":    {CPUModel: "AMD EPYC 7R32"},
		"xeon":    {CPUModel: "Intel(R) Xeon(R) Platinum 8488C"},
		"unnamed": {},
		"t4":      {GPUModel: "Tesla T4", CPUModel: "AMD EPYC 7R32"},
	} {
		objects = append(objects, &v1alpha1.KernelCache{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "team"},
			Spec:       v1alpha1.KernelCacheSpec{Artifact: artifact},
		})
	}
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithStatusSubresource(&v1alpha1.KernelCacheNode{}).Build()
	cpuInfo := filepath.Join(t.TempDir(), "cpuinfo")
	require.NoError(t, os.WriteFile(cpuInfo, []byte("processor\t: 0\nmodel name\t: AMD EPYC 7R32\n\nprocessor\t: 1\nmodel name\t: AMD EPYC 7R32\n"), 0o600))
	reconciler := &KernelCacheNodeReconciler{Client: k8sClient, NodeName: nodeName, DriverRoot: filepath.Join(t.TempDir(), "nvidia"), CPUInfo: cpuInfo}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Name: nodeName}})
	require.NoError(t, err)
	node := &v1alpha1.KernelCacheNode{}
	require.NoError(t, k8sClient.Get(t.Context(), client.ObjectKey{Name: nodeName}, node))
	require.Empty(t, node.Status.GPUModels)
	require.Equal(t, []string{"AMD EPYC 7R32"}, node.Status.CPUModels)
	caches := make([]string, 0, len(node.Status.CacheStatus))
	for name := range node.Status.CacheStatus {
		caches = append(caches, name)
	}
	require.Equal(t, []string{"team/epyc"}, caches)
}
