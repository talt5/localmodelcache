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

package kernelcache

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

const (
	lwsRevision = "5d8c7f9b6"
	lwsModel    = "hf://Qwen/Qwen3-4B"
)

// The commands of the vLLM docs for a LeaderWorkerSet.
var (
	nativeLeaderCommand = []string{
		"vllm", "serve", "Qwen/Qwen3-4B", "--tensor-parallel-size", "2",
		"--nnodes", "$(LWS_GROUP_SIZE)", "--node-rank", "$(LWS_WORKER_INDEX)", "--master-addr", "$(LWS_LEADER_ADDRESS)",
	}
	nativeWorkerCommand = append(append([]string{}, nativeLeaderCommand...), "--headless")
	rayLeaderCommand    = []string{"sh", "-c", "bash /vllm-workspace/examples/ray_serving/multi-node-serving.sh leader --ray_cluster_size=$(LWS_GROUP_SIZE); " +
		"vllm serve Qwen/Qwen3-4B --tensor-parallel-size 2 --distributed-executor-backend ray"}
	rayWorkerCommand = []string{"sh", "-c", "bash /vllm-workspace/examples/ray_serving/multi-node-serving.sh worker --ray_address=$(LWS_LEADER_ADDRESS)"}
)

// lwsCluster has a LeaderWorkerSet qwen whose first group is about to start: its leader qwen-0 and
// its workers qwen-0-1 and on, and the objects of LWS that own them.
type lwsCluster struct {
	mutator *PodMutator
	size    int32
	leader  *corev1.Pod
}

func newLWSCluster(t *testing.T, size int32, leaderCommand []string) *lwsCluster {
	t.Helper()
	leaderWorkerSet := &unstructured.Unstructured{}
	leaderWorkerSet.SetGroupVersionKind(workload.LeaderWorkerSetGVK)
	leaderWorkerSet.SetNamespace("team")
	leaderWorkerSet.SetName("qwen")
	leaderWorkerSet.SetUID("lws-uid")
	require.NoError(t, unstructured.SetNestedField(leaderWorkerSet.Object, int64(size), "spec", "leaderWorkerTemplate", "size"))
	leaderSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "qwen", UID: "leader-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(leaderWorkerSet, workload.LeaderWorkerSetGVK)},
	}}
	leader := lwsPod("qwen-0", size, leaderCommand)
	leader.Labels["leaderworkerset.sigs.k8s.io/worker-index"] = "0"
	leader.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(leaderSet, appsv1.SchemeGroupVersion.WithKind("StatefulSet"))}
	leader.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)}}}

	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	configMap := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
		Data: map[string]string{kernelcacheconfig.KernelCacheConfigKeyName: `{"enabled": true, "artifactSecurity": {"mode": "none"}, ` +
			`"mcvImage": "example/mcv:test", "registry": {"endpoint": "registry.example:5000"}}`},
	}
	mutator := &PodMutator{
		Client:    fake.NewClientBuilder().WithScheme(scheme).WithObjects(leaderWorkerSet, leaderSet).Build(),
		Clientset: k8sfake.NewSimpleClientset(configMap),
		Decoder:   admission.NewDecoder(scheme),
	}
	return &lwsCluster{mutator: mutator, size: size, leader: leader}
}

// lwsPod is a Pod of the group as LWS creates it, before its own webhook adds the worker index
// and the LWS_* variables.
func lwsPod(name string, size int32, command []string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				workload.LeaderWorkerSetNameLabel:         "qwen",
				workload.LeaderWorkerSetRevisionLabel:     lwsRevision,
				workload.LeaderWorkerSetGroupKeyLabel:     "group-key-0",
				"leaderworkerset.sigs.k8s.io/group-index": "0",
			},
			Annotations: map[string]string{
				"leaderworkerset.sigs.k8s.io/size":                 strconv.Itoa(int(size)),
				constants.KernelCacheSupportedAnnotationKey:        "true",
				constants.KernelCacheModelURIAnnotationKey:         lwsModel,
				constants.KernelCacheSidecarInjectionAnnotationKey: "true",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:      "vllm",
			Image:     "vllm/vllm-openai:v0.35.0",
			Command:   command,
			Env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}},
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}},
		}}},
	}
}

// startLeader admits the leader and stores it as the API server would, for its workers to find.
func (c *lwsCluster) startLeader(t *testing.T) (*corev1.Pod, admission.Response) {
	t.Helper()
	request := podCreateRequest(t, c.leader)
	response := c.mutator.Handle(t.Context(), request)
	require.True(t, response.Allowed, response.Result)
	pod := patchedPodWithWarnings(t, request, response)
	pod.Namespace, pod.UID = "team", "leader-uid"
	require.NoError(t, c.mutator.Client.Create(t.Context(), pod.DeepCopy()))
	stored := &corev1.Pod{}
	require.NoError(t, c.mutator.Client.Get(t.Context(), client.ObjectKeyFromObject(pod), stored))
	require.Equal(t, types.UID("leader-uid"), stored.UID)
	workerSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Namespace: "team", Name: "qwen-0", UID: "worker-set-uid",
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(stored, corev1.SchemeGroupVersion.WithKind("Pod"))},
	}}
	require.NoError(t, c.mutator.Client.Create(t.Context(), workerSet))
	return pod, response
}

// worker returns worker index of the group as LWS creates it.
func (c *lwsCluster) worker(index int32, command []string) *corev1.Pod {
	pod := lwsPod("qwen-0-"+strconv.Itoa(int(index)), c.size, command)
	pod.Annotations["leaderworkerset.sigs.k8s.io/leader-name"] = "qwen-0"
	pod.Labels[appsv1.PodIndexLabel] = strconv.Itoa(int(index))
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "StatefulSet", Name: "qwen-0", UID: "worker-set-uid", Controller: ptr.To(true),
	}}
	return pod
}

func (c *lwsCluster) admit(t *testing.T, pod *corev1.Pod) (*corev1.Pod, admission.Response) {
	t.Helper()
	request := podCreateRequest(t, pod)
	response := c.mutator.Handle(t.Context(), request)
	require.True(t, response.Allowed, response.Result)
	return patchedPodWithWarnings(t, request, response), response
}

// identityOf returns the identity that the webhook computes for a Pod as it was admitted, with what
// it recorded on the Pod.
func identityOf(t *testing.T, admitted, patched *corev1.Pod) v1alpha1.KernelCacheIdentity {
	t.Helper()
	identified := admitted.DeepCopy()
	identified.Namespace = "team"
	identified.Labels[constants.KernelCacheWorkloadLabelKey] = patched.Labels[constants.KernelCacheWorkloadLabelKey]
	identified.Annotations[constants.KernelCacheGroupAnnotationKey] = patched.Annotations[constants.KernelCacheGroupAnnotationKey]
	identity, err := identityForPod(identified, lwsModel, kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	return identity
}

// patchedPodWithWarnings is patchedPod for a response that may warn.
func patchedPodWithWarnings(t *testing.T, request admission.Request, response admission.Response) *corev1.Pod {
	t.Helper()
	warnings := response.Warnings
	response.Warnings = nil
	pod := patchedPod(t, request, response)
	response.Warnings = warnings
	return pod
}

// leaderRuntimeHash is the hash of the leader's runtime as it was admitted.
func leaderRuntimeHash(t *testing.T, leader *corev1.Pod) string {
	t.Helper()
	admitted := leader.DeepCopy()
	admitted.Namespace = "team"
	hash, err := cacheidentity.RuntimeHash(buildRuntimeIdentityFactors(admitted, &admitted.Spec.Containers[0], lwsModel, kernelcacheutil.BuiltInCacheFolders()))
	require.NoError(t, err)
	require.NotEmpty(t, hash)
	return hash
}

func recordedGroup(t *testing.T, pod *corev1.Pod) *workload.GroupRecord {
	t.Helper()
	group, err := workload.RecordedGroup(pod)
	require.NoError(t, err)
	return group
}

// Each node of a group compiles its own ranks, so each place in the group captures its own caches,
// named and tagged after it, in both of vLLM's multi-node modes.
func TestLeaderWorkerSetPodsCaptureForTheirPlace(t *testing.T) {
	for name, commands := range map[string][2][]string{
		"vLLM's own":   {nativeLeaderCommand, nativeWorkerCommand},
		"Ray, 2 nodes": {rayLeaderCommand, rayWorkerCommand},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newLWSCluster(t, 2, commands[0])
			leader, response := cluster.startLeader(t)
			require.Empty(t, response.Warnings)
			hash := leaderRuntimeHash(t, cluster.leader)
			require.Equal(t, "qwen", workload.RecordedName(leader))
			require.Equal(t, &workload.GroupRecord{Size: 2, WorkerIndex: 0, LeaderRuntimeHash: hash}, recordedGroup(t, leader))
			plan := capturePlan(t, leader)
			require.Equal(t, constants.KernelCacheTargetImage("registry.example:5000", "team", "qwen", lwsRevision+"-w0"), plan.TargetImage)
			require.Equal(t, hash, plan.RuntimeInfo.LeaderRuntimeHash)

			// A worker serves nothing and has no probe: it captures once its leader is ready.
			worker, response := cluster.admit(t, cluster.worker(1, commands[1]))
			require.Empty(t, response.Warnings)
			require.Equal(t, "qwen", workload.RecordedName(worker))
			require.Equal(t, &workload.GroupRecord{Size: 2, WorkerIndex: 1, LeaderRuntimeHash: hash}, recordedGroup(t, worker))
			plan = capturePlan(t, worker)
			require.Equal(t, constants.KernelCacheTargetImage("registry.example:5000", "team", "qwen", lwsRevision+"-w1"), plan.TargetImage)
			require.Equal(t, hash, plan.RuntimeInfo.LeaderRuntimeHash)

			// The webhook never takes part in scheduling. Each node of the group captures the
			// caches of its own runtime: the CUDA driver's, Triton's and FlashInfer's too.
			for _, pod := range []*corev1.Pod{leader, worker} {
				require.Empty(t, pod.Spec.NodeSelector)
				require.Nil(t, pod.Spec.Affinity)
				requireRuntimeCacheEnv(t, pod.Spec.Containers[0], "/cache/vllm")
			}
		})
	}
}

// The next start of the group mounts the caches of each place in the group in that place only.
func TestLeaderWorkerSetPodsMountTheCachesOfTheirPlace(t *testing.T) {
	cluster := newLWSCluster(t, 3, nativeLeaderCommand)
	leader, _ := cluster.startLeader(t)
	first, _ := cluster.admit(t, cluster.worker(1, nativeWorkerCommand))
	second, _ := cluster.admit(t, cluster.worker(2, nativeWorkerCommand))
	admitted := []*corev1.Pod{cluster.leader, cluster.worker(1, nativeWorkerCommand), cluster.worker(2, nativeWorkerCommand)}

	gpus := &gpuCluster{podMutatorFixture: &podMutatorFixture{pod: cluster.leader}, mutator: cluster.mutator}
	caches := make([]v1alpha1.KernelCache, 0, 3)
	for index, pod := range []*corev1.Pod{leader, first, second} {
		identity := identityOf(t, admitted[index], pod)
		require.Equal(t, strconv.Itoa(index), identity.Factors[cacheidentity.GroupWorkerIndexFactor])
		cache := readyCache("w"+strconv.Itoa(index), identity)
		cache.Spec.Artifact.GPUModel = nvidiaL4
		cache.Spec.Artifact.CachePaths[0].ContainerName = ""
		cache.Spec.Artifact.CachePaths[0].ContainerPath = ""
		require.NoError(t, cluster.mutator.Client.Create(t.Context(), &cache))
		caches = append(caches, cache)
	}
	gpus.addNode(t, "node-a", "nvidia.com/gpu", []string{nvidiaL4}, caches...)

	// The group starts again: the leader is recreated first, and then its workers.
	require.NoError(t, cluster.mutator.Client.Delete(t.Context(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "qwen-0"}}))
	require.NoError(t, cluster.mutator.Client.Delete(t.Context(), &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "qwen-0"}}))
	leader, response := cluster.startLeader(t)
	require.Empty(t, response.Warnings)
	require.Equal(t, []string{"team/w0"}, constants.KernelCacheUsageRefs(leader.Annotations))
	require.False(t, hasCapturePlan(leader))
	requireRuntimeCacheEnv(t, leader.Spec.Containers[0], "/cache/vllm")
	// The leader's runtime is what its workers record, as it was admitted.
	require.Equal(t, leaderRuntimeHash(t, cluster.leader), recordedGroup(t, leader).LeaderRuntimeHash)
	for index, want := range map[int32]string{1: "team/w1", 2: "team/w2"} {
		worker, response := cluster.admit(t, cluster.worker(index, nativeWorkerCommand))
		require.Empty(t, response.Warnings)
		require.Equal(t, []string{want}, constants.KernelCacheUsageRefs(worker.Annotations), "worker %d", index)
		require.False(t, hasCapturePlan(worker))
		requireRuntimeCacheEnv(t, worker.Spec.Containers[0], "/cache/vllm")
	}
}

// A change to the leader's runtime alone, which with Ray tells the workers what to compile,
// gives the workers other caches.
func TestWorkersFollowTheRuntimeOfTheirLeader(t *testing.T) {
	cluster := newLWSCluster(t, 2, rayLeaderCommand)
	cluster.startLeader(t)
	before, _ := cluster.admit(t, cluster.worker(1, rayWorkerCommand))

	changed := newLWSCluster(t, 2, append(append([]string{}, rayLeaderCommand[:2]...), rayLeaderCommand[2]+" --max-model-len 8192"))
	changed.startLeader(t)
	after, _ := changed.admit(t, changed.worker(1, rayWorkerCommand))

	identities := []v1alpha1.KernelCacheIdentity{
		identityOf(t, cluster.worker(1, rayWorkerCommand), before),
		identityOf(t, changed.worker(1, rayWorkerCommand), after),
	}
	require.NotEqual(t, identities[0].Factors[cacheidentity.GroupLeaderRuntimeHashFactor], identities[1].Factors[cacheidentity.GroupLeaderRuntimeHashFactor])
	require.NotEqual(t, identities[0].Footprints.CompatibilityFootprint, identities[1].Footprints.CompatibilityFootprint)
	require.Equal(t, identities[0].Factors[cacheidentity.RuntimeArgsHashFactor], identities[1].Factors[cacheidentity.RuntimeArgsHashFactor],
		"the worker's own command is the same")
}

// Ray orders the nodes of a group after the leader's by their random IDs, so the workers of a
// group of 3 or more get other ranks at each start. The leader always has the first.
func TestRayWorkersOfLargeGroupsAreSkipped(t *testing.T) {
	rayStart := []string{"sh", "-c", "ray start --block --address=$(LWS_LEADER_ADDRESS):6379"}
	tests := map[string]struct {
		size    int32
		command []string
		skipped bool
	}{
		"Ray, 2 nodes":                   {size: 2, command: rayWorkerCommand},
		"Ray, 3 nodes":                   {size: 3, command: rayWorkerCommand, skipped: true},
		"ray start, 3 nodes":             {size: 3, command: rayStart, skipped: true},
		"ray start as arguments":         {size: 4, command: []string{"ray", "start", "--block"}, skipped: true},
		"vLLM's own multi-node, 3 nodes": {size: 3, command: nativeWorkerCommand},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			cluster := newLWSCluster(t, tc.size, rayLeaderCommand)
			leader, response := cluster.startLeader(t)
			require.Empty(t, response.Warnings)
			require.NotNil(t, recordedGroup(t, leader))

			worker := cluster.worker(1, tc.command)
			response = cluster.mutator.Handle(t.Context(), podCreateRequest(t, worker))
			require.True(t, response.Allowed, response.Result)
			if !tc.skipped {
				require.Empty(t, response.Warnings)
				require.NotEmpty(t, response.Patches)
				return
			}
			require.Empty(t, response.Patches)
			require.Len(t, response.Warnings, 1)
			require.Contains(t, response.Warnings[0], "kernel cache skipped: Ray gives the workers of a group of 3 or more nodes other ranks")
		})
	}
}

// A worker's caches depend on its leader's runtime, which only a leader that uses kernel caches
// records.
func TestWorkersOfALeaderWithoutKernelCachesAreSkipped(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	delete(cluster.leader.Annotations, constants.KernelCacheSupportedAnnotationKey)
	_, response := cluster.startLeader(t)
	require.Empty(t, response.Patches)

	response = cluster.mutator.Handle(t.Context(), podCreateRequest(t, cluster.worker(1, nativeWorkerCommand)))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Patches)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "its leader qwen-0 does not use kernel caches")
}

// A worker captures once its leader is ready, which needs a probe on the leader's runtime. Its
// own Pod needs none, and it still mounts what it has.
func TestWorkersCaptureOnlyBehindALeaderWithAProbe(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	cluster.leader.Spec.Containers[0].ReadinessProbe = nil
	leader, response := cluster.startLeader(t)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], `container "vllm" needs a readinessProbe`)
	require.NotNil(t, recordedGroup(t, leader))

	worker, response := cluster.admit(t, cluster.worker(1, nativeWorkerCommand))
	require.Len(t, response.Warnings, 1)
	require.Equal(t, `kernel cache capture skipped: container "vllm" of its leader qwen-0 needs a readinessProbe: `+
		"the workers capture once the leader is ready, after the whole group compiled its kernels", response.Warnings[0])
	require.False(t, hasCapturePlan(worker))
	require.Equal(t, int32(1), recordedGroup(t, worker).WorkerIndex)

	// A startup probe tells as well.
	cluster = newLWSCluster(t, 2, nativeLeaderCommand)
	cluster.leader.Spec.Containers[0].ReadinessProbe = nil
	cluster.leader.Spec.Containers[0].StartupProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)}}}
	cluster.startLeader(t)
	worker, response = cluster.admit(t, cluster.worker(1, nativeWorkerCommand))
	require.Empty(t, response.Warnings)
	require.True(t, hasCapturePlan(worker))
}

// Without a version, no Pod could tell that a cache fits it, and the workers' caches depend on the
// leader's.
func TestLeaderWorkerSetLeaderNeedsAnImageWithAVersion(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	cluster.leader.Spec.Containers[0].Image = "vllm/vllm-openai"
	_, response := cluster.startLeader(t)
	require.Empty(t, response.Patches)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "names no version or digest")
}

// The Pods of a Deployment have no group, even when their template has the webhook's annotation.
func TestDeploymentPodsHaveNoGroup(t *testing.T) {
	cluster := newGPUCluster(t)
	forged, err := json.Marshal(workload.GroupRecord{Size: 2, WorkerIndex: 1, LeaderRuntimeHash: "sha256:" + strings.Repeat("a", 64)})
	require.NoError(t, err)
	cluster.pod.Annotations[constants.KernelCacheGroupAnnotationKey] = string(forged)

	pod := cluster.admit(t)
	require.NotContains(t, pod.Annotations, constants.KernelCacheGroupAnnotationKey)
	require.Equal(t, constants.KernelCacheTargetImage("registry.example:5000", "team", "vllm", "669889f77f"), capturePlan(t, pod).TargetImage)
	require.Empty(t, capturePlan(t, pod).RuntimeInfo.LeaderRuntimeHash)
	pod.Namespace = "team"
	identity, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	for factor := range identity.Factors {
		require.False(t, strings.HasPrefix(factor, "group."), factor)
	}
}

func TestRunsRayWorker(t *testing.T) {
	tests := map[string]struct {
		container corev1.Container
		want      bool
	}{
		"the vLLM docs' Ray worker": {container: corev1.Container{Command: rayWorkerCommand}, want: true},
		"the vLLM docs' Ray leader": {container: corev1.Container{Command: rayLeaderCommand}},
		"ray start in a script":     {container: corev1.Container{Command: []string{"/bin/bash", "-c", "set -e; ray start --address=$(LWS_LEADER_ADDRESS):6379 --block"}}, want: true},
		"ray start as arguments":    {container: corev1.Container{Command: []string{"ray"}, Args: []string{"start", "--block"}}, want: true},
		"ray status":                {container: corev1.Container{Command: []string{"ray", "status"}}},
		"vLLM's own worker":         {container: corev1.Container{Command: nativeWorkerCommand}},
		"the script's leader":       {container: corev1.Container{Args: []string{"multi-node-serving.sh", "leader"}}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, runsRayWorker(&tc.container))
		})
	}
}

// eventRecorder keeps the events that the webhook records, with the object they are about.
type eventRecorder struct {
	events []string
}

func (r *eventRecorder) Eventf(regarding runtime.Object, related runtime.Object, eventType, reason, action, note string, args ...any) {
	object, pod := regarding.(client.Object), related.(client.Object)
	r.events = append(r.events, fmt.Sprintf("%s %s/%s(%s) %s %s/%s %s %s %s: ", regarding.GetObjectKind().GroupVersionKind().Kind,
		object.GetNamespace(), object.GetName(), object.GetUID(), related.GetObjectKind().GroupVersionKind().Kind, pod.GetNamespace(), pod.GetName(),
		eventType, reason, action)+fmt.Sprintf(note, args...))
}

// LWS creates the Pods of a group, so the API server gives it their warnings. The webhook records
// them on the LeaderWorkerSet too, where its users look.
func TestWarningsOfLeaderWorkerSetPodsAreEventsOnIt(t *testing.T) {
	cluster := newLWSCluster(t, 3, rayLeaderCommand)
	recorder := &eventRecorder{}
	cluster.mutator.Recorder = recorder
	_, response := cluster.startLeader(t)
	require.Empty(t, response.Warnings)
	require.Empty(t, recorder.events, "a Pod without warnings records nothing")

	// Each Pod is the related object of its events: the recorder counts events that share their
	// objects, reason and action as one series, which keeps only the first note.
	var want []string
	for index := int32(1); index <= 2; index++ {
		_, response = cluster.admit(t, cluster.worker(index, rayWorkerCommand))
		require.Len(t, response.Warnings, 1)
		want = append(want, fmt.Sprintf("LeaderWorkerSet team/qwen(lws-uid) Pod team/qwen-0-%d Warning KernelCacheSkipped AdmitPod: Pod qwen-0-%d: %s",
			index, index, response.Warnings[0]))
	}
	require.Equal(t, want, recorder.events)

	// A dry run creates nothing, and records nothing.
	request := podCreateRequest(t, cluster.worker(2, rayWorkerCommand))
	request.DryRun = ptr.To(true)
	response = cluster.mutator.Handle(t.Context(), request)
	require.Len(t, response.Warnings, 1)
	require.Len(t, recorder.events, 2)
}

// The warnings of a Pod that the webhook cannot tie to a LeaderWorkerSet reach whoever created it,
// as before.
func TestWarningsOfOtherPodsAreNotEvents(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	recorder := &eventRecorder{}
	cluster.mutator.Recorder = recorder
	orphan := cluster.worker(1, nativeWorkerCommand)
	orphan.OwnerReferences = nil
	response := cluster.mutator.Handle(t.Context(), podCreateRequest(t, orphan))
	require.True(t, response.Allowed, response.Result)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "not owned by a Deployment or a LeaderWorkerSet")
	require.Empty(t, recorder.events)
}

// requireRuntimeCacheEnv checks that the runtime keeps each of its caches in the cache path.
func requireRuntimeCacheEnv(t *testing.T, container corev1.Container, root string) {
	t.Helper()
	for _, variable := range runtimeCacheEnv(root) {
		require.Equal(t, variable.Value, containerEnvValue(container, variable.Name), variable.Name)
	}
}
