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
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	"github.com/talt5/localmodelcache/pkg/kernelcache/blocked"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registry"
)

// The kernel cache only saves time, so nothing about it may keep a Pod from being created, or, once
// it is created, from starting. These tests are about what the webhook does for that.

func TestPodMutatorNeverRefusesAPod(t *testing.T) {
	t.Run("a Pod that it cannot read", func(t *testing.T) {
		fixture := newPodMutatorFixture()
		request := podCreateRequest(t, fixture.pod)
		request.Object.Raw = []byte(`{"spec": {"containers": "none"}}`)
		response := fixture.mutator(t, enabledKernelCache).Handle(t.Context(), request)
		require.True(t, response.Allowed, response.Result)
		require.Empty(t, response.Patches)
		require.Len(t, response.Warnings, 1)
	})
	t.Run("a bug", func(t *testing.T) {
		fixture := newPodMutatorFixture()
		mutator := fixture.mutator(t, enabledKernelCache)
		mutator.Clientset = nil
		response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
		require.True(t, response.Allowed, response.Result)
		require.Empty(t, response.Patches)
		require.Equal(t, admission.Warnings{"kernel cache skipped: the webhook failed; the log of the controller says why"}, admission.Warnings(response.Warnings))
	})
}

// The owner of a Deployment learns that the value of the annotation is wrong. Nobody sees the
// warning that the ReplicaSet controller gets.
func TestInvalidOptInIsAnEvent(t *testing.T) {
	fixture := newPodMutatorFixture()
	fixture.pod.Annotations[constants.KernelCacheSupportedAnnotationKey] = "yes"
	mutator := fixture.mutator(t, enabledKernelCache)
	recorder := &eventRecorder{}
	mutator.Recorder = recorder
	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.Empty(t, response.Patches)
	require.Len(t, recorder.events, 1)
	require.True(t, strings.HasPrefix(recorder.events[0], "Deployment team/vllm(deployment-uid) "), recorder.events[0])
	require.Contains(t, recorder.events[0], `must be true or false, got "yes"`)
}

// admitWithWarnings returns the Pod as the webhook changes it, and its warnings.
func (c *gpuCluster) admitWithWarnings(t *testing.T) (*corev1.Pod, string) {
	t.Helper()
	request := podCreateRequest(t, c.pod)
	response := c.mutator.Handle(t.Context(), request)
	pod := patchedPodWithWarnings(t, request, response)
	return pod, strings.Join(response.Warnings, "\n")
}

// setImage gives a cache another image, on the nodes as well.
func (c *gpuCluster) setImage(t *testing.T, cache *v1alpha1.KernelCache, image string) {
	t.Helper()
	require.NoError(t, c.mutator.Client.Get(t.Context(), client.ObjectKeyFromObject(cache), cache))
	cache.Spec.Artifact.ImageReference = image
	require.NoError(t, c.mutator.Client.Update(t.Context(), cache))
}

// mountedCaches are the caches that a Pod has.
func mountedCaches(pod *corev1.Pod) []string {
	return constants.KernelCacheUsageRefs(pod.Annotations)
}

// onlyRegistry serves the manifests of the repositories that it is given, and no others.
func onlyRegistry(t *testing.T, repositories ...string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/manifests/") {
			return
		}
		for _, repository := range repositories {
			if strings.HasPrefix(r.URL.Path, "/v2/"+repository+"/") {
				w.Header().Set("Content-Type", "application/vnd.oci.image.manifest.v1+json")
				w.Header().Set("Docker-Content-Digest", r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:])
				w.Header().Set("Content-Length", "2")
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://")
}

const testDigest = "@sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

// The kubelet pulls the image of every cache of a Pod, also on a node of another GPU model, so one
// that is gone would keep the Pod from starting everywhere.
func TestACacheWhoseImageIsGoneIsLeftOut(t *testing.T) {
	cluster := newGPUCluster(t)
	host := onlyRegistry(t, "team/l4")
	settings := `{"enabled": true, "artifactSecurity": {"mode": "none"}, "mcvImage": "example/mcv:test", "registry": {"insecure": true, "endpoint": "` + host + `"}}`
	cluster.mutator = cluster.podMutatorFixture.mutator(t, settings)
	cluster.mutator.RegistryProbe = &registry.Probe{Timeout: time.Second}
	t4, l4 := cluster.cache(t, "t4", teslaT4), cluster.cache(t, "l4", nvidiaL4)
	cluster.setImage(t, &t4, host+"/team/t4"+testDigest)
	cluster.setImage(t, &l4, host+"/team/l4"+testDigest)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4)
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4}, l4)
	lost := make(chan event.GenericEvent, 1)
	cluster.mutator.LostImages = lost

	pod, warnings := cluster.admitWithWarnings(t)
	require.Equal(t, []string{nvidiaL4}, offeredModels(t, pod))
	require.Equal(t, []string{"team/l4"}, mountedCaches(pod))
	for _, volume := range pod.Spec.Volumes {
		require.False(t, volume.Image != nil && strings.Contains(volume.Image.Reference, "/team/t4"), "the kubelet would pull it")
	}
	require.Contains(t, warnings, "KernelCache team/t4 fits the Pod, but the registry does not have the image")
	require.Contains(t, warnings, "; delete KernelCache team/t4. Pods start without a kernel cache until a Pod has captured a new one and a node has it")
	require.NotContains(t, warnings, "team/l4")
	require.True(t, hasCapturePlan(pod), "another cache can replace the lost one")

	require.Len(t, lost, 1, "the controller learns which cache lost its image")
	require.Equal(t, client.ObjectKey{Namespace: "team", Name: "t4"}, client.ObjectKeyFromObject((<-lost).Object))
	lost <- event.GenericEvent{}
	cluster.admitWithWarnings(t) // must not wait for a controller that is busy, or not the leader
}

// A deleted cache that a backup or GitOps creates again fails its check, since its image went with it. Its
// signature is not the problem.
func TestARestoredCacheWhoseImageIsGoneSaysSo(t *testing.T) {
	cluster := newGPUCluster(t)
	cluster.mutator = cluster.podMutatorFixture.mutator(t, `{"enabled": true, "artifactSecurity": {"mode": "cert"}, "mcvImage": "example/mcv:test", "registry": {"endpoint": "registry.example"}}`)
	t4 := cluster.cache(t, "t4", teslaT4)
	t4.Status.Verification = &v1alpha1.KernelCacheVerificationStatus{
		Mode: "cert", State: v1alpha1.KernelCacheArtifactSecurityStateFailed,
		Reason: "ImageNotFound", Message: "the registry does not have the image example/t4" + testDigest,
	}
	require.NoError(t, cluster.mutator.Client.Update(t.Context(), &t4))
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4})

	pod, warnings := cluster.admitWithWarnings(t)
	require.Empty(t, mountedCaches(pod))
	require.Contains(t, warnings, "KernelCache team/t4 fits the Pod, but the registry does not have the image")
	require.Contains(t, warnings, "; delete KernelCache team/t4. Pods start without a kernel cache until a Pod has captured a new one")
	require.NotContains(t, warnings, "signature")
	require.True(t, hasCapturePlan(pod), "another cache can replace the lost one")
}

// During a rollout the next Pods can start before a node has the cache that the first one captured. Their
// owner must not take the new cache for the one to delete.
func TestAMissingImageNamesTheCacheThatReplacesIt(t *testing.T) {
	cluster := newGPUCluster(t)
	host := onlyRegistry(t, "team/new")
	settings := `{"enabled": true, "artifactSecurity": {"mode": "none"}, "mcvImage": "example/mcv:test", "registry": {"insecure": true, "endpoint": "` + host + `"}}`
	cluster.mutator = cluster.podMutatorFixture.mutator(t, settings)
	cluster.mutator.RegistryProbe = &registry.Probe{Timeout: time.Second}
	old, other, replacement := cluster.cache(t, "a-old", teslaT4), cluster.cache(t, "b-other", nvidiaL4), cluster.cache(t, "c-new", teslaT4)
	cluster.setImage(t, &old, host+"/team/old"+testDigest)
	cluster.setImage(t, &other, host+"/team/new"+testDigest)
	cluster.setImage(t, &replacement, host+"/team/new"+testDigest)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, old)
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4})

	pod, warnings := cluster.admitWithWarnings(t)
	require.Empty(t, mountedCaches(pod))
	require.Contains(t, warnings, "; delete KernelCache team/a-old, which KernelCache team/c-new replaces once Pods can load it")
	require.Contains(t, warnings, "KernelCache team/c-new fits the Pod, but no node has it ready yet")
	require.NotContains(t, warnings, "delete KernelCache team/c-new")
}

// Two caches can fit a Pod, such as after its Deployment was created again. The next one is taken when
// the first cannot be used.
func TestTheNextCacheReplacesOneWhoseImageIsGone(t *testing.T) {
	cluster := newGPUCluster(t)
	host := onlyRegistry(t, "team/second")
	settings := `{"enabled": true, "artifactSecurity": {"mode": "none"}, "mcvImage": "example/mcv:test", "registry": {"insecure": true, "endpoint": "` + host + `"}}`
	cluster.mutator = cluster.podMutatorFixture.mutator(t, settings)
	cluster.mutator.RegistryProbe = &registry.Probe{Timeout: time.Second}
	first, second := cluster.cache(t, "a", teslaT4), cluster.cache(t, "b", teslaT4)
	cluster.setImage(t, &first, host+"/team/first"+testDigest)
	cluster.setImage(t, &second, host+"/team/second"+testDigest)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, first, second)

	pod := cluster.admit(t)
	require.Equal(t, []string{"team/b"}, mountedCaches(pod))
	require.False(t, hasCapturePlan(pod))
}

// setCacheState changes what a node says about a cache.
func (c *gpuCluster) setCacheState(t *testing.T, node string, cache v1alpha1.KernelCache, state v1alpha1.KernelCacheNodePreparationState, since time.Duration, message string) {
	t.Helper()
	kernelCacheNode := &v1alpha1.KernelCacheNode{}
	require.NoError(t, c.mutator.Client.Get(t.Context(), client.ObjectKey{Name: node}, kernelCacheNode))
	info := kernelCacheNodeInfo(cache, state)
	info.LastUpdate, info.Message = metav1.NewTime(time.Now().Add(-since)), message
	kernelCacheNode.Status.CacheStatus[cache.Namespace+"/"+cache.Name] = info
	require.NoError(t, c.mutator.Client.Update(t.Context(), kernelCacheNode))
}

// A Pod waits on a node that cannot pull one of its caches, and nothing but the scheduler decides
// which node it gets. The cache is left out while the Pod can land on such a node.
func TestACacheThatANodeCannotGetIsLeftOut(t *testing.T) {
	const pulling = v1alpha1.KernelCacheNodePreparationStatePulling
	failed := func(t *testing.T, cluster *gpuCluster, cache v1alpha1.KernelCache) {
		cluster.setCacheState(t, "broken", cache, v1alpha1.KernelCacheNodePreparationStateError, time.Minute, "ErrImagePull: x509: unknown authority")
	}
	changeNode := func(change func(*corev1.Node)) func(*testing.T, *gpuCluster, v1alpha1.KernelCache) {
		return func(t *testing.T, cluster *gpuCluster, cache v1alpha1.KernelCache) {
			failed(t, cluster, cache)
			node := &corev1.Node{}
			require.NoError(t, cluster.mutator.Client.Get(t.Context(), client.ObjectKey{Name: "broken"}, node))
			change(node)
			status := node.Status
			require.NoError(t, cluster.mutator.Client.Update(t.Context(), node))
			node.Status = status
			require.NoError(t, cluster.mutator.Client.Status().Update(t.Context(), node))
		}
	}
	taint := corev1.Taint{Key: "broken", Effect: corev1.TaintEffectNoSchedule}
	for name, test := range map[string]struct {
		change  func(*testing.T, *gpuCluster, v1alpha1.KernelCache)
		warning string
	}{
		"the node failed": {change: failed, warning: "the node broken, which the Pod can land on, cannot get it: ErrImagePull: x509"},
		"the node hangs": {change: func(t *testing.T, c *gpuCluster, cache v1alpha1.KernelCache) {
			c.setCacheState(t, "broken", cache, pulling, 11*time.Minute, "")
		}, warning: "still waits for it"},
		"the node pulls it": {change: func(t *testing.T, c *gpuCluster, cache v1alpha1.KernelCache) {
			c.setCacheState(t, "broken", cache, pulling, time.Minute, "")
		}},
		"the node is cordoned": {change: changeNode(func(node *corev1.Node) { node.Spec.Unschedulable = true })},
		"the node is tainted":  {change: changeNode(func(node *corev1.Node) { node.Spec.Taints = []corev1.Taint{taint} })},
		"the Pod tolerates the taint": {change: func(t *testing.T, cluster *gpuCluster, cache v1alpha1.KernelCache) {
			changeNode(func(node *corev1.Node) { node.Spec.Taints = []corev1.Taint{taint} })(t, cluster, cache)
			cluster.pod.Spec.Tolerations = []corev1.Toleration{{Key: "broken", Operator: corev1.TolerationOpExists}}
		}, warning: "the node broken"},
		"the node only prefers other Pods": {change: changeNode(func(node *corev1.Node) {
			node.Spec.Taints = []corev1.Taint{{Key: "broken", Effect: corev1.TaintEffectPreferNoSchedule}}
		}), warning: "the node broken"},
		"the Pod selects another node": {change: func(t *testing.T, cluster *gpuCluster, cache v1alpha1.KernelCache) {
			failed(t, cluster, cache)
			cluster.pod.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "healthy"}
		}},
		"the node has no GPU to offer": {change: changeNode(func(node *corev1.Node) { node.Status.Allocatable = nil })},
		"the node is gone": {change: func(t *testing.T, cluster *gpuCluster, cache v1alpha1.KernelCache) {
			failed(t, cluster, cache)
			require.NoError(t, cluster.mutator.Client.Delete(t.Context(), &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "broken"}}))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			cache := cluster.cache(t, "t4", teslaT4)
			cluster.addNode(t, "healthy", "nvidia.com/gpu", []string{teslaT4}, cache)
			cluster.addNode(t, "broken", "nvidia.com/gpu", []string{teslaT4}, cache)
			test.change(t, cluster, cache)

			pod, warnings := cluster.admitWithWarnings(t)
			require.False(t, hasCapturePlan(pod), "the cache exists")
			if test.warning == "" {
				require.Empty(t, warnings)
				require.Equal(t, []string{"team/t4"}, mountedCaches(pod))
				return
			}
			require.Contains(t, warnings, test.warning)
			require.Empty(t, mountedCaches(pod))
			require.Empty(t, pod.Spec.InitContainers)
		})
	}
}

// A cache is captured minutes before the first node has it. A Pod that starts in between compiles its
// kernels, and its owner learns why. It does not capture the same cache once more.
func TestACacheThatNoNodeHasYetIsReportedAndNotCapturedAgain(t *testing.T) {
	cluster := newGPUCluster(t)
	t4 := cluster.cache(t, "t4", teslaT4)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4)
	cluster.setCacheState(t, "node-a", t4, v1alpha1.KernelCacheNodePreparationStatePulling, time.Second, "")

	pod, warnings := cluster.admitWithWarnings(t)
	require.Empty(t, pod.Spec.InitContainers)
	require.Contains(t, warnings, "KernelCache team/t4 fits the Pod, but no node has it ready yet")

	// A model without a cache is still captured.
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4})
	pod, warnings = cluster.admitWithWarnings(t)
	require.Contains(t, warnings, "team/t4")
	require.True(t, hasCapturePlan(pod))
}

// The controller replaces a Pod that the kernel cache keeps from starting. Its replacement, and the
// other Pods of the revision, start without the kernel cache.
func TestPodsOfABlockedRevisionStartWithoutTheKernelCache(t *testing.T) {
	cluster := newGPUCluster(t)
	t4 := cluster.cache(t, "t4", teslaT4)
	cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4)
	cluster.addNode(t, "node-b", "nvidia.com/gpu", []string{nvidiaL4})
	cluster.mutator.Blocked = blocked.NewMemory()
	pod := cluster.admit(t)
	require.NotEmpty(t, pod.Spec.InitContainers)

	pod.Namespace = "team"
	cluster.mutator.Blocked.Hold(blocked.KeyOf(pod), "the init container does not start: ImagePullBackOff")
	pod, warnings := cluster.admitWithWarnings(t)
	require.Equal(t, cluster.pod.Spec, pod.Spec, "neither a cache nor a capture")
	require.Empty(t, mountedCaches(pod))
	require.Equal(t, "vllm", pod.Labels[constants.KernelCacheWorkloadLabelKey])
	require.Contains(t, warnings, "kernel cache skipped: ")
	require.Contains(t, warnings, "ImagePullBackOff")

	cluster.mutator.Blocked.Release(blocked.Key("team", "vllm", "669889f77f"))
	require.NotEmpty(t, cluster.admit(t).Spec.InitContainers)
}

// A policy that runs after the webhook can refuse what the webhook adds, such as image volumes. The
// ReplicaSet controller tries again, and that Pod must get through.
func TestPodAfterARefusedOneIsLeftAlone(t *testing.T) {
	const policy = `admission webhook "policy.example" denied the request: volume type image is not allowed`
	for name, test := range map[string]struct {
		condition appsv1.ReplicaSetCondition
		plain     bool
	}{
		"refused by a policy":        {condition: appsv1.ReplicaSetCondition{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: policy}, plain: true},
		"no message":                 {condition: appsv1.ReplicaSetCondition{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate"}, plain: true},
		"a quota is used up":         {condition: appsv1.ReplicaSetCondition{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedCreate", Message: `pods "vllm-1" is forbidden: exceeded quota: gpus`}},
		"a Pod could not be deleted": {condition: appsv1.ReplicaSetCondition{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionTrue, Reason: "FailedDelete", Message: policy}},
		"no longer":                  {condition: appsv1.ReplicaSetCondition{Type: appsv1.ReplicaSetReplicaFailure, Status: corev1.ConditionFalse, Reason: "FailedCreate", Message: policy}},
	} {
		t.Run(name, func(t *testing.T) {
			cluster := newGPUCluster(t)
			t4 := cluster.cache(t, "t4", teslaT4)
			cluster.addNode(t, "node-a", "nvidia.com/gpu", []string{teslaT4}, t4)
			cluster.mutator.Blocked = blocked.NewMemory()
			replicaSet := &appsv1.ReplicaSet{}
			require.NoError(t, cluster.mutator.Client.Get(t.Context(), client.ObjectKeyFromObject(cluster.replicaSet), replicaSet))
			replicaSet.Status.Conditions = []appsv1.ReplicaSetCondition{test.condition}
			require.NoError(t, cluster.mutator.Client.Status().Update(t.Context(), replicaSet))

			dryRun := podCreateRequest(t, cluster.pod)
			dryRun.DryRun = ptr.To(true)
			require.True(t, cluster.mutator.Handle(t.Context(), dryRun).Allowed)
			_, held := cluster.mutator.Blocked.Held(blocked.Key("team", "vllm", "669889f77f"))
			require.False(t, held, "a dry run costs no Pod its cache")

			pod, warnings := cluster.admitWithWarnings(t)
			_, held = cluster.mutator.Blocked.Held(blocked.Key("team", "vllm", "669889f77f"))
			require.Equal(t, test.plain, held)
			if !test.plain {
				require.Empty(t, warnings)
				require.Equal(t, []string{"team/t4"}, mountedCaches(pod))
				return
			}
			require.Equal(t, cluster.pod.Spec, pod.Spec)
			require.Equal(t, cluster.pod.Labels, pod.Labels, "the Pod is as its Deployment made it")
			require.Equal(t, cluster.pod.Annotations, pod.Annotations)
			require.Contains(t, warnings, "the API server refused the last Pod: "+cmpMessage(test.condition))

			// The ReplicaSet controller drops the condition once it created the Pod.
			replicaSet.Status.Conditions = nil
			require.NoError(t, cluster.mutator.Client.Status().Update(t.Context(), replicaSet))
			pod, _ = cluster.admitWithWarnings(t)
			require.Empty(t, pod.Spec.InitContainers, "the next Pods would be refused as well")
		})
	}
}

func cmpMessage(condition appsv1.ReplicaSetCondition) string {
	if condition.Message == "" {
		return condition.Reason
	}
	return condition.Message
}

// A StatefulSet says nowhere that its Pods are refused, but creates the same name again.
func TestLeaderWorkerSetPodAfterARefusedOneIsLeftAlone(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	cluster.mutator.Blocked = blocked.NewMemory()
	name := client.ObjectKey{Namespace: "team", Name: "qwen-0"}

	dryRun := podCreateRequest(t, cluster.leader)
	dryRun.DryRun = ptr.To(true)
	require.True(t, cluster.mutator.Handle(t.Context(), dryRun).Allowed)
	require.False(t, cluster.mutator.Blocked.NotCreated(name), "a dry run creates nothing")

	// The API server refuses this one: it never exists.
	pod, response := cluster.admit(t, cluster.leader)
	require.Empty(t, response.Warnings)
	require.GreaterOrEqual(t, findContainerIndex(pod.Spec.InitContainers, gpumodel.LinkerContainerName), 0)

	pod, response = cluster.admit(t, cluster.leader)
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "was not created")
	require.Equal(t, cluster.leader.Spec, pod.Spec)
	require.Equal(t, cluster.leader.Annotations, pod.Annotations)

	// The next ones have the group on them, which their workers need, and no kernel cache.
	cluster.mutator.Blocked.Created(name)
	pod, response = cluster.startLeader(t)
	require.Len(t, response.Warnings, 1)
	require.Equal(t, cluster.leader.Spec, pod.Spec)
	require.NotNil(t, recordedGroup(t, pod))
	worker, response := cluster.admit(t, cluster.worker(1, nativeWorkerCommand))
	require.Empty(t, response.Warnings, "the workers have caches of their own")
	require.NotEmpty(t, worker.Spec.InitContainers)
}

// The controller can be slower than the owner of a Pod, which then asks for the Pod a second time.
func TestAPodThatExistsWasNotRefused(t *testing.T) {
	cluster := newLWSCluster(t, 2, nativeLeaderCommand)
	cluster.mutator.Blocked = blocked.NewMemory()
	cluster.startLeader(t)
	require.True(t, cluster.mutator.Blocked.NotCreated(client.ObjectKey{Namespace: "team", Name: "qwen-0"}), "nobody told the memory yet")
	pod, response := cluster.admit(t, cluster.leader)
	require.Empty(t, response.Warnings)
	require.NotEmpty(t, pod.Spec.InitContainers)
}

// A Pod given a cache whose registry is down waits in ImagePullBackOff until the registry is back,
// even on a node that has the image, so it starts without the cache instead.
func TestPodMutatorSkipsACacheWhoseRegistryIsUnreachable(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	fixture, mutator := mountableFixtureWithImage(t, address+"/team/cache"+testDigest)
	mutator.RegistryProbe = &registry.Probe{Timeout: time.Second}

	response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))
	require.True(t, response.Allowed, response.Result)
	require.False(t, patchesSpec(response), "the Pod spec must not be changed")
	require.Len(t, response.Warnings, 1)
	require.Contains(t, response.Warnings[0], "unreachable")
}
