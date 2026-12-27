/*
Copyright 2026 The KServe Authors.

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

package reconcilers

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubernetesfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

const (
	teslaT4 = "Tesla T4"
	// testCPU is the CPU of the nodes without an NVIDIA GPU in the tests.
	testCPU  = "AMD EPYC 7R32"
	nvidiaL4 = "NVIDIA L4"
	// testTargetImage is where the webhook sends the captures of the test revision.
	testTargetImage = "registry.example/team/cache:session"
)

var kernelcacheconfigForTest = kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test"}

// linkerFinishedAt is when the linker of the test Pods ended, just before their runtime started.
var linkerFinishedAt = metav1.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

func sha(value string) string {
	digest := sha256.Sum256([]byte(value))
	return "sha256:" + hex.EncodeToString(digest[:])
}

// testPlan is the capture plan that the webhook writes into the linker of the test Pods.
func testPlan() captureconfig.Plan {
	return captureconfig.Plan{
		Version:     captureconfig.PlanVersion,
		TargetImage: testTargetImage,
		CachePaths:  []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"}},
		Volumes:     []captureconfig.Volume{{Name: "kernel-cache-runtime-0"}},
		RuntimeInfo: captureconfig.RuntimeInfo{ModelURIHash: sha("hf://Qwen/Qwen3-0.6B"), CommandHash: sha("vllm serve")},
	}
}

// linkerStatus is the status of a Pod whose linker finished with a decision.
func linkerStatus(decision gpumodel.Decision) corev1.PodStatus {
	message, err := json.Marshal(decision)
	if err != nil {
		panic(err)
	}
	return corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{{
		Name:  gpumodel.LinkerContainerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: string(message), FinishedAt: linkerFinishedAt}},
	}}}
}

// readyStatus is the status of a Pod whose runtime is ready after the linker made its decision.
func readyStatus(decision gpumodel.Decision) corev1.PodStatus {
	status := linkerStatus(decision)
	status.Phase = corev1.PodRunning
	status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "vllm", Ready: true,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: linkerFinishedAt}},
	}}
	return status
}

// captureHarness is one revision of a Deployment whose Pods capture.
type captureHarness struct {
	*KernelCacheCaptureControllerReconciler
	replicaSet *appsv1.ReplicaSet
	clientset  *kubernetesfake.Clientset
	// refuse is what the API server answers to the capture container, if it refuses it.
	refuse error
}

func newCaptureHarness(t *testing.T, objects ...client.Object) *captureHarness {
	t.Helper()
	return newCaptureHarnessWithConfig(t, `{"enabled":true,"mcvImage":"example/mcv:test","artifactSecurity":{"mode":"none"}}`, objects...)
}

func newCaptureHarnessWithConfig(t *testing.T, config string, objects ...client.Object) *captureHarness {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, appsv1.AddToScheme, rbacv1.AddToScheme, v1alpha1.AddToScheme} {
		require.NoError(t, add(scheme))
	}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: "model", Namespace: "team", UID: "deployment-uid"}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "model-669889f77f", Namespace: "team", UID: "replicaset-uid",
		Labels:          map[string]string{appsv1.DefaultDeploymentUniqueLabelKey: "669889f77f"},
		OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(deployment, appsv1.SchemeGroupVersion.WithKind("Deployment"))},
	}}
	objects = append(objects, deployment, replicaSet,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team"}},
		&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: constants.LocalModelConfigMapName, Namespace: constants.SystemNamespace},
			Data:       map[string]string{"kernelcache": config},
		})
	harness := &captureHarness{replicaSet: replicaSet}
	// The fake client applies a subresource update to the status only. The API server applies an
	// update of the ephemeralcontainers subresource to them.
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).
		WithIndex(&corev1.Event{}, podUIDOfEvent, func(event client.Object) []string {
			return []string{string(event.(*corev1.Event).InvolvedObject.UID)}
		}).
		WithStatusSubresource(&v1alpha1.KernelCacheCapture{}).
		WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, subResource string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResource != "ephemeralcontainers" {
				return c.SubResource(subResource).Update(ctx, obj, opts...)
			}
			if harness.refuse != nil {
				return harness.refuse
			}
			current := &corev1.Pod{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), current); err != nil {
				return err
			}
			for _, existing := range current.Spec.EphemeralContainers {
				for _, wanted := range obj.(*corev1.Pod).Spec.EphemeralContainers {
					if existing.Name == wanted.Name && !equalJSON(existing, wanted) {
						return apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, obj.GetName(), nil)
					}
				}
			}
			return c.Update(ctx, obj)
		}}).
		Build()
	clientset := kubernetesfake.NewSimpleClientset()
	// The API server gives each object a UID, which a token is bound to.
	clientset.PrependReactor("create", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		secret := action.(k8stesting.CreateAction).GetObject().(*corev1.Secret)
		if secret.UID == "" {
			secret.UID = types.UID("uid-" + secret.Name)
		}
		return false, nil, nil
	})
	clientset.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "token" {
			return false, nil, nil
		}
		request := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenRequest).DeepCopy()
		request.Status.Token = "registry-token"
		request.Status.ExpirationTimestamp = metav1.NewTime(time.Now().Add(10 * time.Minute))
		return true, request, nil
	})
	harness.KernelCacheCaptureControllerReconciler = &KernelCacheCaptureControllerReconciler{
		Client: k8sClient, Reader: k8sClient, Clientset: clientset, Recorder: events.NewFakeRecorder(4),
		OperatorNamespace: "localmodelcache", OperatorServiceAccount: "operator",
	}
	harness.clientset = clientset
	return harness
}

func equalJSON(a, b any) bool {
	first, _ := json.Marshal(a)
	second, _ := json.Marshal(b)
	return string(first) == string(second)
}

// capturePod is a Pod of the revision, as the webhook makes it.
func (h *captureHarness) capturePod(t *testing.T, name string, status corev1.PodStatus) *corev1.Pod {
	t.Helper()
	plan, err := captureconfig.MarshalPlan(testPlan())
	require.NoError(t, err)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: "team", UID: types.UID(name),
			Labels:          map[string]string{constants.KernelCacheWorkloadLabelKey: "model", appsv1.DefaultDeploymentUniqueLabelKey: "669889f77f"},
			Annotations:     map[string]string{constants.KernelCacheNodeGroupAnnotationKey: "gpu-workers"},
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(h.replicaSet, appsv1.SchemeGroupVersion.WithKind("ReplicaSet"))},
		},
		Spec: corev1.PodSpec{
			NodeName: "gpu-node",
			InitContainers: []corev1.Container{{
				Name: gpumodel.LinkerContainerName,
				Env:  []corev1.EnvVar{{Name: captureconfig.PlanEnv, Value: plan}},
			}},
			Containers: []corev1.Container{{
				Name:           "vllm",
				Image:          "vllm/vllm-openai:v0.35.0",
				VolumeMounts:   []corev1.VolumeMount{{Name: "kernel-cache-runtime-0", MountPath: "/var/cache/vllm"}},
				ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}},
			}},
			Volumes: []corev1.Volume{{Name: "kernel-cache-runtime-0", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		},
		Status: status,
	}
}

// reconcilePod adds a Pod of the revision, as the webhook makes it, and reconciles it.
func (h *captureHarness) reconcilePod(t *testing.T, name string, status corev1.PodStatus) ctrl.Result {
	t.Helper()
	h.addPod(t, h.capturePod(t, name, status))
	return h.reconcile(t, name)
}

func (h *captureHarness) addPod(t *testing.T, pod *corev1.Pod) {
	t.Helper()
	require.NoError(t, h.Create(t.Context(), pod))
	_, err := h.clientset.CoreV1().Pods(pod.Namespace).Create(t.Context(), pod.DeepCopy(), metav1.CreateOptions{})
	require.NoError(t, err)
}

func (h *captureHarness) reconcile(t *testing.T, name string) ctrl.Result {
	t.Helper()
	result, err := h.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: name}})
	require.NoError(t, err)
	return result
}

func (h *captureHarness) pod(t *testing.T, name string) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: name}, pod))
	return pod
}

func (h *captureHarness) updatePod(t *testing.T, name string, change func(*corev1.Pod)) {
	t.Helper()
	pod := h.pod(t, name)
	change(pod)
	status := pod.Status
	require.NoError(t, h.Update(t.Context(), pod))
	pod.Status = status
	require.NoError(t, h.Status().Update(t.Context(), pod))
}

func (h *captureHarness) capture(t *testing.T, name string) *v1alpha1.KernelCacheCapture {
	t.Helper()
	capture := &v1alpha1.KernelCacheCapture{}
	require.NoError(t, h.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: name}, capture))
	return capture
}

// captures returns the target images of the captures by their GPU model.
func (h *captureHarness) captures(t *testing.T) map[string]string {
	t.Helper()
	list := &v1alpha1.KernelCacheCaptureList{}
	require.NoError(t, h.List(t.Context(), list))
	images := map[string]string{}
	for _, capture := range list.Items {
		images[capture.Spec.GPUModel] = capture.Spec.TargetImage
	}
	return images
}

// captureContainer returns the capture container of a Pod and its configuration, or nil.
func (h *captureHarness) captureContainer(t *testing.T, name string) (*corev1.EphemeralContainer, captureconfig.CaptureConfig) {
	t.Helper()
	pod := h.pod(t, name)
	var found *corev1.EphemeralContainer
	for index := range pod.Spec.EphemeralContainers {
		if strings.HasPrefix(pod.Spec.EphemeralContainers[index].Name, captureContainerPrefix) {
			require.Nil(t, found, "the Pod has one capture container")
			found = &pod.Spec.EphemeralContainers[index]
		}
	}
	if found == nil {
		return nil, captureconfig.CaptureConfig{}
	}
	for _, env := range found.Env {
		if env.Name == captureconfig.CaptureConfigEnv {
			config, err := captureconfig.ParseCaptureConfig(env.Value)
			require.NoError(t, err)
			return found, config
		}
	}
	t.Fatalf("the capture container of %s has no configuration", name)
	return nil, captureconfig.CaptureConfig{}
}

// target returns where the capture container of a Pod pushes to, or nothing when it has none.
func (h *captureHarness) target(t *testing.T, pod string) string {
	t.Helper()
	_, config := h.captureContainer(t, pod)
	return config.TargetImage
}

// endCapture ends the capture container of a Pod with a termination message.
func (h *captureHarness) endCapture(t *testing.T, name string, terminated corev1.ContainerStateTerminated) {
	t.Helper()
	container, _ := h.captureContainer(t, name)
	require.NotNil(t, container)
	h.updatePod(t, name, func(pod *corev1.Pod) {
		pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name: container.Name, State: corev1.ContainerState{Terminated: &terminated},
		}}
	})
}

// The first Pod whose runtime is ready claims the capture of its GPU model, and the controller adds
// the capture container to it.
func TestCaptureControllerStartsTheCaptureContainerOfAReadyPod(t *testing.T) {
	harness := newCaptureHarness(t)
	result := harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	require.Equal(t, captureCheckInterval, result.RequeueAfter, "the controller follows the capture")

	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	require.Equal(t, "true", capture.Labels[constants.KernelCacheCaptureGeneratedLabelKey])
	require.Equal(t, v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "model"}, capture.Spec.SourceRef)
	require.Equal(t, teslaT4, capture.Spec.GPUModel)
	require.Equal(t, testTargetImage+"-tesla-t4", capture.Spec.TargetImage)
	require.Equal(t, testPlan().CachePaths, capture.Spec.CachePaths)
	require.Equal(t, types.UID("replicaset-uid"), capture.OwnerReferences[0].UID)
	require.False(t, *capture.OwnerReferences[0].BlockOwnerDeletion)

	session := capture.Status.ActiveSession
	require.NotNil(t, session)
	require.Equal(t, v1alpha1.KernelCacheCaptureSession{ID: session.ID, PodName: "pod", NodeName: "gpu-node", RequestedNodeGroup: "gpu-workers"}, *session)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, capture.Status.Phase)
	require.Equal(t, runtimeResultCapturingState, capture.Status.RuntimeResult[runtimeResultStateKey])
	require.Equal(t, session.ID, capture.Status.RuntimeResult[runtimeResultCaptureSessionIDKey])
	condition := meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.Equal(t, "capturing in Pod pod", condition.Message)

	container, config := harness.captureContainer(t, "pod")
	require.NotNil(t, container)
	require.Equal(t, captureContainerName(session.ID), container.Name)
	require.Equal(t, "example/mcv:test", container.Image)
	require.Equal(t, captureconfig.CaptureConfig{
		Version:        captureconfig.CurrentVersion,
		CacheDir:       "/workspace/cache/0",
		TargetImage:    capture.Spec.TargetImage,
		Capture:        captureconfig.CaptureIdentity{Name: capture.Name, Namespace: "team", SessionID: session.ID},
		CachePaths:     testPlan().CachePaths,
		ChangedAfter:   "2026-12-18T10:00:00Z",
		SizeLimitBytes: 8 << 30,
	}, config)
	require.Contains(t, container.Env, corev1.EnvVar{Name: captureconfig.CaptureModeEnv, Value: "true"})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "GOMAXPROCS", Value: captureGOMAXPROCS})
	require.Equal(t, []corev1.VolumeMount{{Name: "kernel-cache-runtime-0", MountPath: "/workspace/cache/0", ReadOnly: true}}, container.VolumeMounts)
	require.Equal(t, corev1.TerminationMessageFallbackToLogsOnError, container.TerminationMessagePolicy)
	require.Empty(t, container.Resources, "an ephemeral container has none, and nothing counts it")
	require.Equal(t, ptr.To[int64](0), container.SecurityContext.RunAsUser, "the runtime runs as the root user of its image")
	require.Equal(t, ptr.To(false), container.SecurityContext.AllowPrivilegeEscalation)
	require.Equal(t, []corev1.Capability{"ALL"}, container.SecurityContext.Capabilities.Drop)

	require.Equal(t, captureCheckInterval, harness.reconcile(t, "pod").RequeueAfter)
	again, _ := harness.captureContainer(t, "pod")
	require.Equal(t, container, again, "a second run adds no container")
}

// The capture container packs at most kernelcache.captureSizeLimit; 0 means no limit.
func TestCaptureControllerLimitsTheSizeOfTheCapture(t *testing.T) {
	for limit, want := range map[string]int64{`"512Mi"`: 512 << 20, `"0"`: 0} {
		t.Run(limit, func(t *testing.T) {
			harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"mcvImage":"example/mcv:test","artifactSecurity":{"mode":"none"},"captureSizeLimit":`+limit+`}`)
			harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
			_, config := harness.captureContainer(t, "pod")
			require.Equal(t, want, config.SizeLimitBytes)
		})
	}
}

// The capture starts once the runtime compiled its kernels, which vLLM does before it is ready.
func TestCaptureControllerWaitsForTheRuntime(t *testing.T) {
	harness := newCaptureHarness(t)
	status := linkerStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true})
	status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vllm", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
	require.Equal(t, ctrl.Result{}, harness.reconcilePod(t, "pod", status), "the update that makes the runtime ready brings the Pod back")
	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	require.Nil(t, capture.Status.ActiveSession)
	container, _ := harness.captureContainer(t, "pod")
	require.Nil(t, container)

	harness.updatePod(t, "pod", func(pod *corev1.Pod) {
		pod.Status = readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true})
	})
	harness.reconcile(t, "pod")
	require.Equal(t, "pod", harness.capture(t, capture.Name).Status.ActiveSession.PodName)
}

// The controller records what the capture container wrote when it ended, with what it knows
// itself, and the capture reconciler completes the capture from it.
func TestCaptureControllerRecordsTheResultOfTheCaptureContainer(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	image := "registry.example/team/cache@sha256:" + strings.Repeat("a", 64)
	harness.endCapture(t, "pod", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"` + image + `","cacheSizeBytes":1234,"completedAt":"2026-12-18T10:05:00Z"}`})
	require.Equal(t, ctrl.Result{}, harness.reconcile(t, "pod"))

	result := harness.capture(t, capture.Name).Status.RuntimeResult
	plan := testPlan()
	cachePaths, _ := json.Marshal(plan.CachePaths)
	runtimeInfo, _ := json.Marshal(plan.RuntimeInfo)
	require.Equal(t, map[string]string{
		runtimeResultStateKey:            runtimeResultSucceededState,
		runtimeResultImageReferenceKey:   image,
		runtimeResultCacheSizeBytesKey:   "1234",
		runtimeResultCompletedAtKey:      "2026-12-18T10:05:00Z",
		runtimeResultCachePathsKey:       string(cachePaths),
		runtimeResultRuntimeInfoKey:      string(runtimeInfo),
		runtimeResultSourcePodNameKey:    "pod",
		runtimeResultSourcePodUIDKey:     "pod",
		runtimeResultCaptureSessionIDKey: capture.Status.ActiveSession.ID,
		runtimeResultStartedAtKey:        capture.Status.RuntimeResult[runtimeResultStartedAtKey],
	}, result)

	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)
	completed := harness.capture(t, capture.Name)
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, completed.Status.Phase)
	require.Equal(t, image, completed.Status.Artifact.ImageReference)
	require.Equal(t, teslaT4, completed.Status.Artifact.GPUModel)
	require.Equal(t, int64(1234), *completed.Status.CapturedCacheSizeBytes)

	// A late update of the Pod changes nothing.
	require.Equal(t, ctrl.Result{}, harness.reconcile(t, "pod"))
	require.Equal(t, completed.Status, harness.capture(t, capture.Name).Status)
}

// Policy engines such as Kyverno replace the tag of an image with its digest after the webhook saw
// the Pod. The Pods that look for the cache still name the tag, so its identity must too, or none
// would find it.
func TestCaptureKeepsTheImageThatThePodWasAdmittedWith(t *testing.T) {
	const admitted = "vllm/vllm-openai:v0.35.0"
	image := "registry.example/team/cache@sha256:" + strings.Repeat("a", 64)
	harness := newCaptureHarness(t)
	addPod := func(name string) {
		pod := harness.capturePod(t, name, readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
		plan := testPlan()
		plan.RuntimeInfo.RuntimeImage = admitted
		value, err := captureconfig.MarshalPlan(plan)
		require.NoError(t, err)
		pod.Spec.InitContainers[0].Env = []corev1.EnvVar{{Name: captureconfig.PlanEnv, Value: value}}
		pod.Spec.Containers[0].Image = admitted + "@sha256:" + strings.Repeat("d", 64)
		harness.addPod(t, pod)
		harness.reconcile(t, name)
	}
	addPod("first")
	harness.endCapture(t, "first", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"` + image + `"}`})
	harness.reconcile(t, "first")
	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)

	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, capture.Status.Phase)
	asAdmitted := harness.pod(t, "first").Spec.Containers[0]
	asAdmitted.Image = admitted
	want, err := testPlan().RuntimeInfo.Identity("team", capture.Spec.SourceRef.Kind, "model", &asAdmitted, nil)
	require.NoError(t, err)
	require.Equal(t, want, capture.Status.Artifact.Identity)

	addPod("second")
	container, _ := harness.captureContainer(t, "second")
	require.Nil(t, container, "the cache fits the next Pod")
}

// A capture container whose image is in another repository than the capture's does not complete
// the capture.
func TestCaptureReconcilerRefusesAnImageOfAnotherRepository(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	harness.endCapture(t, "pod", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"registry.example/other/image@sha256:` + strings.Repeat("a", 64) + `"}`})
	harness.reconcile(t, "pod")
	reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
	_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
	require.NoError(t, err)
	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, capture.Status.Phase)
	require.Nil(t, capture.Status.Artifact)
	condition := meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType)
	require.Equal(t, kernelCacheCaptureReasonInvalidResult, condition.Reason)
	require.Contains(t, condition.Message, "not in the repository")
}

// A Pod whose capture failed, or found nothing new, does not capture again. Another Pod of the
// revision does: its runtime may have compiled what the other had not, and a registry that was
// down may be up.
func TestCaptureControllerLetsAnotherPodCaptureAgain(t *testing.T) {
	for name, test := range map[string]struct {
		result  string
		message string
	}{
		"failed":     {result: `{"state":"Failed","reason":"CaptureFailed","message":"the registry is down"}`, message: "capturing in Pod second after the last attempt failed: the registry is down"},
		"no kernels": {result: `{"state":"Failed","reason":"NoKernels","message":"no compiled kernels found"}`, message: "capturing in Pod second after the last attempt failed: no compiled kernels found"},
		"unchanged":  {result: `{"state":"Unchanged","message":"nothing new"}`, message: "capturing in Pod second, since Pod first found no new kernels"},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newCaptureHarness(t)
			decision := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
			harness.reconcilePod(t, "first", readyStatus(decision))
			// The second Pod waits while the first captures.
			require.Equal(t, captureCheckInterval, harness.reconcilePod(t, "second", readyStatus(decision)).RequeueAfter)
			container, _ := harness.captureContainer(t, "second")
			require.Nil(t, container)

			harness.endCapture(t, "first", corev1.ContainerStateTerminated{ExitCode: 0, Message: test.result})
			harness.reconcile(t, "first")
			reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
			require.NoError(t, err)
			capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
			require.True(t, isTerminalCapture(capture), capture.Status.Phase)

			require.Equal(t, ctrl.Result{}, harness.reconcile(t, "first"), "the first Pod does not capture again")
			require.Equal(t, "first", harness.capture(t, capture.Name).Status.ActiveSession.PodName)

			harness.reconcile(t, "second")
			capture = harness.capture(t, capture.Name)
			require.Equal(t, "second", capture.Status.ActiveSession.PodName)
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, capture.Status.Phase)
			require.Equal(t, test.message, meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType).Message)
			require.Equal(t, capture.Spec.TargetImage, harness.target(t, "second"))

			// A Pod captures once, so the two Pods do not take turns.
			harness.endCapture(t, "second", corev1.ContainerStateTerminated{ExitCode: 0, Message: test.result})
			harness.reconcile(t, "second")
			_, err = reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
			require.NoError(t, err)
			require.True(t, isTerminalCapture(harness.capture(t, capture.Name)))
			require.Equal(t, ctrl.Result{}, harness.reconcile(t, "first"))
			require.Equal(t, "second", harness.capture(t, capture.Name).Status.ActiveSession.PodName)
			require.Len(t, harness.pod(t, "first").Spec.EphemeralContainers, 1)
		})
	}
}

// A complete capture whose cache does not fit the Pods of its revision anymore, such as after an
// upgrade that counts more of a runtime's settings, or whose KernelCache was deleted, is captured
// again by the next of its Pods that loaded no cache. One whose KernelCache is being deleted waits,
// since the deletion may take along the image that capturing again pushes.
func TestCaptureControllerCapturesAnOutdatedCacheAgain(t *testing.T) {
	image := "registry.example/team/cache@sha256:" + strings.Repeat("a", 64)
	for name, test := range map[string]struct {
		kernelCache string
		plan        func(*captureconfig.Plan)
		manual      bool
		message     string
		wait        bool
	}{
		"the cache fits": {kernelCache: "present"},
		"the cache does not fit": {
			kernelCache: "present",
			plan:        func(plan *captureconfig.Plan) { plan.RuntimeInfo.RuntimeEnvHash = sha("HF_HUB_OFFLINE=1") },
			message:     "capturing in Pod second, since the cache that Pod first captured does not fit it",
		},
		"its KernelCache was deleted":      {message: "capturing in Pod second, since KernelCache model-cache was deleted"},
		"its KernelCache is being deleted": {kernelCache: "deleting", wait: true},
		"a capture that you made":          {manual: true},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newCaptureHarness(t)
			decision := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
			harness.reconcilePod(t, "first", readyStatus(decision))
			harness.endCapture(t, "first", corev1.ContainerStateTerminated{Message: `{"state":"Succeeded","imageReference":"` + image + `"}`})
			harness.reconcile(t, "first")
			reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
			_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
			require.NoError(t, err)
			capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, capture.Status.Phase)
			// The KernelCache reconciler links the capture to the KernelCache that it created.
			capture.Status.KernelCacheRef = &v1alpha1.NamespacedName{Namespace: "team", Name: "model-cache"}
			require.NoError(t, harness.Status().Update(t.Context(), capture))
			if test.manual {
				capture = harness.capture(t, capture.Name)
				delete(capture.Labels, constants.KernelCacheCaptureGeneratedLabelKey)
				require.NoError(t, harness.Update(t.Context(), capture))
			}
			if test.kernelCache != "" {
				kernelCache := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: "model-cache", Namespace: "team", Finalizers: []string{"test/keep"}}}
				require.NoError(t, harness.Create(t.Context(), kernelCache))
				if test.kernelCache == "deleting" {
					require.NoError(t, harness.Delete(t.Context(), kernelCache))
				}
			}

			second := harness.capturePod(t, "second", readyStatus(decision))
			if test.plan != nil {
				plan := testPlan()
				test.plan(&plan)
				value, err := captureconfig.MarshalPlan(plan)
				require.NoError(t, err)
				second.Spec.InitContainers[0].Env = []corev1.EnvVar{{Name: captureconfig.PlanEnv, Value: value}}
			}
			harness.addPod(t, second)
			result := harness.reconcile(t, "second")
			capture = harness.capture(t, capture.Name)
			if test.message == "" {
				require.Equal(t, v1alpha1.KernelCacheCapturePhaseComplete, capture.Status.Phase)
				require.Equal(t, "first", capture.Status.ActiveSession.PodName)
				container, _ := harness.captureContainer(t, "second")
				require.Nil(t, container)
				if test.wait {
					require.Equal(t, captureCheckInterval, result.RequeueAfter)
				} else {
					require.Equal(t, ctrl.Result{}, result)
				}
				return
			}
			require.Equal(t, "second", capture.Status.ActiveSession.PodName)
			require.Equal(t, v1alpha1.KernelCacheCapturePhaseCapturing, capture.Status.Phase)
			require.Nil(t, capture.Status.Artifact)
			require.Nil(t, capture.Status.KernelCacheRef)
			require.Equal(t, test.message, meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType).Message)
			require.Equal(t, capture.Spec.TargetImage, harness.target(t, "second"))
			// The Pod that captured the outdated cache does not capture again.
			require.Equal(t, ctrl.Result{}, harness.reconcile(t, "first"))
		})
	}
}

// A Deployment that is deleted and created again has Pods of the same revision, whose capture has the
// name of the one that goes with the old Deployment. That one deletes its image first. The Pod waits
// for it, and then captures into one of its own.
func TestCaptureControllerWaitsForTheCaptureOfADeletedDeployment(t *testing.T) {
	const name = "model-kcc-669889f77f-tesla-t4"
	for _, phase := range []v1alpha1.KernelCacheCapturePhase{
		v1alpha1.KernelCacheCapturePhaseComplete, v1alpha1.KernelCacheCapturePhaseFailed, v1alpha1.KernelCacheCapturePhasePending,
	} {
		t.Run(string(phase), func(t *testing.T) {
			old := completeCapture(name, someImage("registry.example"), constants.KernelCacheImageFinalizer)
			old.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "model-669889f77f", UID: "deleted-uid", Controller: ptr.To(true)}}
			old.Status.Phase = phase
			old.Status.ActiveSession = nil
			harness := newCaptureHarness(t, old)
			require.NoError(t, harness.Delete(t.Context(), old))

			result := harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
			require.Equal(t, captureCheckInterval, result.RequeueAfter)
			require.Empty(t, harness.target(t, "pod"))
			current := harness.capture(t, name)
			require.Equal(t, types.UID("deleted-uid"), current.OwnerReferences[0].UID, "the capture still goes with its old owner")
			require.Equal(t, phase, current.Status.Phase)

			current.Finalizers = nil
			require.NoError(t, harness.Update(t.Context(), current))
			harness.reconcile(t, "pod")
			current = harness.capture(t, name)
			require.Equal(t, types.UID("replicaset-uid"), current.OwnerReferences[0].UID)
			require.Equal(t, "pod", current.Status.ActiveSession.PodName)
			require.Equal(t, current.Spec.TargetImage, harness.target(t, "pod"))
		})
	}
}

// The owner of a Pod learns from an event what its capture holds, or why there is none.
func TestCaptureControllerRecordsAnEventForEachResult(t *testing.T) {
	image := "registry.example/team/cache@sha256:" + strings.Repeat("a", 64)
	const name = "model-kcc-669889f77f-tesla-t4"
	for result, want := range map[string]string{
		`{"state":"Succeeded","imageReference":"` + image + `","kernels":"tilelang 10, triton 28"}`: "Normal KernelCacheCaptured KernelCacheCapture " + name + " has what the runtime compiled: compiled files of tilelang 10, triton 28",
		`{"state":"Succeeded","imageReference":"` + image + `"}`:                                    "Normal KernelCacheCaptured KernelCacheCapture " + name + " has what the runtime compiled: vLLM's compiled models",
		`{"state":"Unchanged","message":"nothing new"}`:                                             "Warning KernelCacheNotCaptured KernelCacheCapture " + name + " found nothing, so the next Pods compile their kernels again: nothing new",
		`{"state":"Failed","reason":"NoKernels","message":"no 100% match"}`:                         "Warning KernelCacheCaptureFailed KernelCacheCapture " + name + " failed, so the next Pods compile their kernels again: no 100% match",
	} {
		t.Run(want, func(t *testing.T) {
			harness := newCaptureHarness(t)
			recorder := &regardingRecorder{}
			harness.Recorder = recorder
			harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
			require.Empty(t, recorder.notes)
			harness.endCapture(t, "pod", corev1.ContainerStateTerminated{Message: result})
			for range 2 {
				harness.reconcile(t, "pod")
			}
			require.Equal(t, []string{want}, recorder.notes, "once")
			require.Equal(t, "pod", recorder.regarding[0].(*corev1.Pod).Name)
		})
	}
}

// Only one Pod claims a capture, also when two try at once.
func TestClaimCaptureOnce(t *testing.T) {
	harness := newCaptureHarness(t)
	decision := gpumodel.Decision{GPUModel: teslaT4, Identified: true}
	harness.reconcilePod(t, "first", linkerStatus(decision))
	key := client.ObjectKey{Namespace: "team", Name: "model-kcc-669889f77f-tesla-t4"}
	first, err := claimCapture(t.Context(), harness.Client, harness.Client, key, harness.capturePod(t, "first", readyStatus(decision)), nil)
	require.NoError(t, err)
	require.NotNil(t, first)
	second, err := claimCapture(t.Context(), harness.Client, harness.Client, key, harness.capturePod(t, "second", readyStatus(decision)), nil)
	require.NoError(t, err)
	require.Nil(t, second)
	require.Equal(t, "first", harness.capture(t, key.Name).Status.ActiveSession.PodName)
}

// The kubelet updates the Pod's status between the controller's read and its update, which
// conflicts. The controller tries again soon, without an error, and the capture goes on.
func TestCaptureControllerTriesAgainAfterAConflict(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.refuse = apierrors.NewConflict(schema.GroupResource{Resource: "pods"}, "pod", errors.New("the object has been modified"))
	harness.addPod(t, harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true})))
	result, err := harness.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "pod"}})
	require.NoError(t, err)
	require.Positive(t, result.RequeueAfter)
	require.LessOrEqual(t, result.RequeueAfter, 5*time.Second)
	capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	require.Equal(t, "pod", capture.Status.ActiveSession.PodName)
	require.NotEqual(t, runtimeResultFailedState, capture.Status.RuntimeResult[runtimeResultStateKey])

	harness.refuse = nil
	harness.reconcile(t, "pod")
	container, _ := harness.captureContainer(t, "pod")
	require.NotNil(t, container)
}

// A capture that cannot start fails, and another Pod captures. The Pod is not affected.
func TestCaptureControllerFailsASessionThatCannotStart(t *testing.T) {
	t.Run("Kubernetes refuses the container", func(t *testing.T) {
		harness := newCaptureHarness(t)
		harness.refuse = apierrors.NewForbidden(schema.GroupResource{Resource: "pods/ephemeralcontainers"}, "pod", nil)
		harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
		result := harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult
		require.Equal(t, runtimeResultFailedState, result[runtimeResultStateKey])
		require.Equal(t, kernelcacheutil.KernelCacheCaptureReasonRefused, result[runtimeResultReasonKey])
		require.Contains(t, result[runtimeResultMessageKey], "Kubernetes refused the capture container in Pod pod")

		// Every Pod of the revision would be refused alike: none tries again.
		reconciler := &KernelCacheCaptureReconciler{Client: harness.Client, Reader: harness.Client}
		_, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}})
		require.NoError(t, err)
		capture := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
		require.Equal(t, v1alpha1.KernelCacheCapturePhaseFailed, capture.Status.Phase)
		require.Equal(t, kernelcacheutil.KernelCacheCaptureReasonRefused, meta.FindStatusCondition(capture.Status.Conditions, kernelCacheCaptureReadyConditionType).Reason)
		harness.reconcilePod(t, "second", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
		require.Equal(t, "pod", harness.capture(t, capture.Name).Status.ActiveSession.PodName)
		container, _ := harness.captureContainer(t, "second")
		require.Nil(t, container)
	})
	t.Run("the Pod was admitted with other registry settings", func(t *testing.T) {
		harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"registry":{"endpoint":"registry.example","auth":{"type":"serviceAccountToken","pushRoleRef":{"kind":"ClusterRole","name":"pusher"},"pullRoleRef":{"kind":"ClusterRole","name":"puller"}}}}`)
		harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
		result := harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult
		require.Equal(t, runtimeResultFailedState, result[runtimeResultStateKey])
		require.Contains(t, result[runtimeResultMessageKey], "admitted with other registry settings")
	})
	t.Run("the Pod mounts other registry access", func(t *testing.T) {
		harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"registry":{"endpoint":"registry.example","auth":{"type":"serviceAccountToken","pushRoleRef":{"kind":"ClusterRole","name":"pusher"},"pullRoleRef":{"kind":"ClusterRole","name":"puller"}}}}`)
		pod := harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
		pod.Annotations[registryauth.AccessSecretAnnotation] = registryauth.AccessNamePrefix + "pod"
		pod.Spec.Volumes = append(pod.Spec.Volumes, registryAccessVolume(registryauth.AccessNamePrefix+"another-pod"))
		harness.addPod(t, pod)
		harness.reconcile(t, "pod")
		result := harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult
		require.Equal(t, runtimeResultFailedState, result[runtimeResultStateKey])
		require.Contains(t, result[runtimeResultMessageKey], "admitted with other registry settings")
		container, _ := harness.captureContainer(t, "pod")
		require.Nil(t, container)
	})
}

// A result belongs to the session that started its container. One read before another session
// began is dropped.
func TestCaptureControllerRecordsOnlyTheResultOfTheActiveSession(t *testing.T) {
	harness := newCaptureHarness(t)
	harness.reconcilePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	stale := harness.capture(t, "model-kcc-669889f77f-tesla-t4")
	stale.Status.ActiveSession.ID = "an-earlier-session"
	require.NoError(t, harness.recordCaptureResult(t.Context(), harness.pod(t, "pod"), stale, testPlan(), map[string]string{
		runtimeResultStateKey: runtimeResultSucceededState, "imageReference": testTargetImage + "@" + sha("image"),
	}))
	require.Equal(t, runtimeResultCapturingState, harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult[runtimeResultStateKey])
}

// registryAccessVolume is the volume through which the webhook gives a Pod its registry access,
// as the API server stores it: with the default mode that it adds.
func registryAccessVolume(secretName string) corev1.Volume {
	return corev1.Volume{Name: "mcv-registry-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To[int32](0o644),
		Sources: []corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Optional: ptr.To(true),
			Items: []corev1.KeyToPath{{Key: registryauth.AccessKey, Path: registryauth.AccessKey}},
		}}},
	}}}
}

// A registry with a CA of its own and no tokens: the capture container mounts the CA that the
// webhook gave the Pod.
func TestCaptureContainerMountsTheCAOfTheRegistry(t *testing.T) {
	harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"registry":{"endpoint":"registry.example","caConfigMapRef":{"name":"registry-ca","key":"ca.crt"},"auth":{"type":"none"}}}`)
	pod := harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "mcv-registry-access", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
		DefaultMode: ptr.To[int32](0o644),
		Sources: []corev1.VolumeProjection{{ConfigMap: &corev1.ConfigMapProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: "registry-ca"}, Optional: ptr.To(true),
			Items: []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
		}}},
	}}})
	harness.addPod(t, pod)
	harness.reconcile(t, "pod")

	container, _ := harness.captureContainer(t, "pod")
	require.NotNil(t, container, "result: %v", harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult)
	require.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "mcv-registry-access", MountPath: "/var/run/secrets/mcv-registry", ReadOnly: true})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "MCV_REGISTRY_CA_FILE", Value: "/var/run/secrets/mcv-registry/ca.crt"})
}

// The capture container mounts the Pod's registry access, which the controller writes to a
// Secret of the Pod and renews while it captures.
func TestCaptureControllerGivesTheCaptureContainerRegistryAccess(t *testing.T) {
	harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"registry":{"endpoint":"registry.example","auth":{"type":"serviceAccountToken","pushRoleRef":{"kind":"ClusterRole","name":"pusher"},"pullRoleRef":{"kind":"ClusterRole","name":"puller"}}}}`)
	pod := harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	pod.Annotations[registryauth.AccessSecretAnnotation] = registryauth.AccessNamePrefix + "pod"
	pod.Spec.Volumes = append(pod.Spec.Volumes, registryAccessVolume(registryauth.AccessNamePrefix+"pod"))
	harness.addPod(t, pod)
	harness.reconcile(t, "pod")

	container, _ := harness.captureContainer(t, "pod")
	require.NotNil(t, container)
	require.Contains(t, container.VolumeMounts, corev1.VolumeMount{Name: "mcv-registry-access", MountPath: "/var/run/secrets/mcv-registry", ReadOnly: true})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "MCV_REGISTRY_ACCESS_FILE", Value: "/var/run/secrets/mcv-registry/access.json"})
	secret, err := harness.clientset.CoreV1().Secrets("team").Get(t.Context(), registryauth.AccessNamePrefix+"pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, string(secret.Data[registryauth.AccessKey]), "registry-token")
	binding := &rbacv1.RoleBinding{}
	require.NoError(t, harness.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: registryauth.TokenRequesterRole}, binding))
	require.NoError(t, harness.Get(t.Context(), client.ObjectKey{Namespace: "team", Name: registryauth.PusherRoleBindingName("model-kcc-669889f77f-tesla-t4")}, binding))

	// While the capture runs, the controller renews the token before it expires.
	secrets := harness.clientset.CoreV1().Secrets("team")
	secret.Data[registryauth.AccessKey] = []byte(`{"registry":"registry.example","username":"user","token":"old-token","expiresAt":"` +
		time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`)
	_, err = secrets.Update(t.Context(), secret, metav1.UpdateOptions{})
	require.NoError(t, err)
	harness.updatePod(t, "pod", func(pod *corev1.Pod) {
		pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name: container.Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}}
	})
	require.Equal(t, captureCheckInterval, harness.reconcile(t, "pod").RequeueAfter)
	secret, err = secrets.Get(t.Context(), registryauth.AccessNamePrefix+"pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, string(secret.Data[registryauth.AccessKey]), "registry-token")
}

const pullSecretRegistry = `{"enabled":true,"artifactSecurity":{"mode":"none"},"registry":{"endpoint":"registry.example","auth":{"type":"pullSecret","pullSecretName":"kernel-cache"}}}` //nolint:gosec // the name of a Secret

// pullSecretCapturePod is a Pod that captures with the login of its pull secret.
func pullSecretCapturePod(t *testing.T, harness *captureHarness) *corev1.Pod {
	t.Helper()
	pod := harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	pod.Annotations[registryauth.AccessSecretAnnotation] = registryauth.AccessNamePrefix + "pod"
	pod.Spec.Volumes = append(pod.Spec.Volumes, registryAccessVolume(registryauth.AccessNamePrefix+"pod"))
	pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "artifactory"}}
	return pod
}

// The capture container gets the login of the Pod's pull secret in the same way as a token, without a
// ServiceAccount or RoleBinding for it.
func TestCaptureControllerGivesTheCaptureContainerTheLoginOfAPullSecret(t *testing.T) {
	harness := newCaptureHarnessWithConfig(t, pullSecretRegistry, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "team", Name: "artifactory"}, Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example":{"username":"pusher","password":"pull-secret-password"}}}`)},
	})
	harness.addPod(t, pullSecretCapturePod(t, harness))
	harness.reconcile(t, "pod")

	container, _ := harness.captureContainer(t, "pod")
	require.NotNil(t, container, "result: %v", harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult)
	require.Contains(t, container.Env, corev1.EnvVar{Name: "MCV_REGISTRY_ACCESS_FILE", Value: "/var/run/secrets/mcv-registry/access.json"})
	require.Contains(t, container.Env, corev1.EnvVar{Name: "MCV_REGISTRY_ALLOWED_ENDPOINT", Value: "registry.example"})
	secrets := harness.clientset.CoreV1().Secrets("team")
	access, err := secrets.Get(t.Context(), registryauth.AccessNamePrefix+"pod", metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, string(access.Data[registryauth.AccessKey]), "pull-secret-password")
	raw, err := json.Marshal([]any{harness.pod(t, "pod"), harness.capture(t, "model-kcc-669889f77f-tesla-t4")})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "pull-secret-password", "the login is only in the Secret")
	bindings, accounts := &rbacv1.RoleBindingList{}, &corev1.ServiceAccountList{}
	require.NoError(t, harness.List(t.Context(), bindings))
	require.NoError(t, harness.List(t.Context(), accounts))
	require.Empty(t, bindings.Items)
	require.Empty(t, accounts.Items)
}

// The pull secret can go between the admission of the Pod and its capture. The capture fails and says
// why, and the next Pod of the revision captures.
func TestCaptureControllerFailsTheCaptureOfAPodWithoutALogin(t *testing.T) {
	harness := newCaptureHarnessWithConfig(t, pullSecretRegistry)
	harness.addPod(t, pullSecretCapturePod(t, harness))
	harness.reconcile(t, "pod")

	container, _ := harness.captureContainer(t, "pod")
	require.Nil(t, container)
	result := harness.capture(t, "model-kcc-669889f77f-tesla-t4").Status.RuntimeResult
	require.Equal(t, runtimeResultFailedState, result[runtimeResultStateKey])
	require.Contains(t, result[runtimeResultMessageKey], "the Pod has no login to the kernel cache registry registry.example: its pull secret artifactory does not exist")
	require.True(t, kernelcacheutil.CaptureCanRetry(result[runtimeResultReasonKey]))
}

// The capture container reads what the runtime writes, which a runtime that runs as root keeps to
// itself. On OpenShift the runtime has the user that the platform gave it by now.
func TestCaptureContainerRunsAsTheRuntimeUser(t *testing.T) {
	tests := []struct {
		name          string
		podUser       *int64
		nonRoot       *bool
		containerUser *int64
		want          *int64
	}{
		{name: "root runtime", want: ptr.To[int64](0)},
		// The Pod's user applies to the ephemeral container as well.
		{name: "Pod user", podUser: ptr.To[int64](1000)},
		{name: "runtime container user", containerUser: ptr.To[int64](1000680000), want: ptr.To[int64](1000680000)},
		{name: "non-root Pod", nonRoot: ptr.To(true)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			harness := newCaptureHarness(t)
			pod := harness.capturePod(t, "pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
			pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: test.podUser, RunAsNonRoot: test.nonRoot}
			pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: test.containerUser}
			harness.addPod(t, pod)
			harness.reconcile(t, "pod")
			container, _ := harness.captureContainer(t, "pod")
			require.NotNil(t, container)
			require.Equal(t, test.want, container.SecurityContext.RunAsUser)
		})
	}
}

// An ephemeral container cannot mount a folder of a volume. It mounts the volume, and captures
// the folder in it.
func TestCaptureContainerReadsTheFolderOfTheRuntime(t *testing.T) {
	plan := testPlan()
	plan.Volumes[0].SubPath = "vllm"
	pod := (&captureHarness{replicaSet: &appsv1.ReplicaSet{}}).capturePod(t, "pod", readyStatus(gpumodel.Decision{Identified: true}))
	capture := &v1alpha1.KernelCacheCapture{ObjectMeta: metav1.ObjectMeta{Name: "capture", Namespace: "team"}, Spec: v1alpha1.KernelCacheCaptureSpec{TargetImage: testTargetImage}}
	container, err := captureContainer(pod, plan, capture, "session", &kernelcacheconfigForTest)
	require.NoError(t, err)
	var config captureconfig.CaptureConfig
	for _, env := range container.Env {
		if env.Name == captureconfig.CaptureConfigEnv {
			config, err = captureconfig.ParseCaptureConfig(env.Value)
			require.NoError(t, err)
		}
	}
	require.Equal(t, "/workspace/cache/0/vllm", config.CacheDir)
	require.Equal(t, []corev1.VolumeMount{{Name: "kernel-cache-runtime-0", MountPath: "/workspace/cache/0", ReadOnly: true}}, container.VolumeMounts)

	pod.Spec.Volumes = nil
	_, err = captureContainer(pod, plan, capture, "session", &kernelcacheconfigForTest)
	require.ErrorContains(t, err, `the Pod has no volume "kernel-cache-runtime-0"`)
}

func TestCaptureContainerResult(t *testing.T) {
	started := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	terminated := func(state corev1.ContainerStateTerminated) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: captureContainerName("session"), State: corev1.ContainerState{Terminated: &state}}}
	}
	waiting := func(reason string) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: captureContainerName("session"), State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: "details"}}}}
	}
	tests := []struct {
		name     string
		statuses []corev1.ContainerStatus
		elapsed  time.Duration
		want     map[string]string
	}{
		{name: "not started yet", elapsed: time.Minute},
		{name: "pulls its image", statuses: waiting("ContainerCreating"), elapsed: 10 * time.Minute},
		{name: "cannot pull its image for a while", statuses: waiting("ImagePullBackOff"), elapsed: captureStartTimeout - time.Second},
		{
			name: "cannot pull its image", statuses: waiting("ImagePullBackOff"), elapsed: captureStartTimeout,
			want: failedCaptureResult("the capture container did not start in 5m0s: ImagePullBackOff: details"),
		},
		{
			name: "never ends", statuses: []corev1.ContainerStatus{{Name: captureContainerName("session"), State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}, elapsed: captureTimeout,
			want: failedCaptureResult("the capture did not finish in 1h0m0s"),
		},
		{name: "never gets a status", elapsed: captureTimeout, want: failedCaptureResult("the capture did not finish in 1h0m0s")},
		{
			name: "unchanged", statuses: terminated(corev1.ContainerStateTerminated{Message: `{"state":"Unchanged","message":"nothing new"}`}),
			want: map[string]string{runtimeResultStateKey: runtimeResultUnchangedState, runtimeResultMessageKey: "nothing new"},
		},
		{
			name: "no kernels", statuses: terminated(corev1.ContainerStateTerminated{ExitCode: 1, Message: `{"state":"Failed","reason":"NoKernels","message":"no cache"}`}),
			want: map[string]string{runtimeResultStateKey: runtimeResultFailedState, runtimeResultReasonKey: kernelCacheCaptureReasonNoKernels, runtimeResultMessageKey: "no cache"},
		},
		{
			name: "too large", statuses: terminated(corev1.ContainerStateTerminated{ExitCode: 1, Message: `{"state":"Failed","reason":"CacheTooLarge","message":"9Gi"}`}),
			want: map[string]string{runtimeResultStateKey: runtimeResultFailedState, runtimeResultReasonKey: kernelCacheCaptureReasonTooLarge, runtimeResultMessageKey: "9Gi"},
		},
		{
			name: "out of memory", statuses: terminated(corev1.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"}),
			want: failedCaptureResult("the capture container ran out of the Pod's memory"),
		},
		{
			name: "ended without a result", statuses: terminated(corev1.ContainerStateTerminated{ExitCode: 2, Reason: "Error", Message: "Traceback: boom\n"}),
			want: failedCaptureResult("the capture container ended with exit code 2 (Error): Traceback: boom"),
		},
		{
			name: "a result in no known state", statuses: terminated(corev1.ContainerStateTerminated{ExitCode: 0, Reason: "Completed", Message: `{"state":"Capturing"}`}),
			want: failedCaptureResult(`the capture container ended with exit code 0 (Completed): {"state":"Capturing"}`),
		},
		{
			name: "a long message", statuses: terminated(corev1.ContainerStateTerminated{Message: `{"state":"Failed","reason":"CaptureFailed","message":"` + strings.Repeat("x", 3000) + `"}`}),
			want: map[string]string{runtimeResultStateKey: runtimeResultFailedState, runtimeResultReasonKey: kernelCacheCaptureReasonFailed, runtimeResultMessageKey: strings.Repeat("x", maxCaptureMessageLength)},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: corev1.PodStatus{EphemeralContainerStatuses: test.statuses}}
			got, done := captureContainerResult(pod, "session", started, started.Add(test.elapsed))
			require.Equal(t, test.want != nil, done)
			require.Equal(t, test.want, got)
		})
	}
}

func TestRuntimeStart(t *testing.T) {
	later := metav1.NewTime(linkerFinishedAt.Add(time.Minute))
	pod := &corev1.Pod{Status: corev1.PodStatus{
		StartTime: &metav1.Time{Time: linkerFinishedAt.Add(-time.Hour)},
		InitContainerStatuses: []corev1.ContainerStatus{
			{Name: "first", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: linkerFinishedAt}}},
			{Name: "second", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{FinishedAt: later}}},
			// A sidecar that runs as an init container never ends.
			{Name: "sidecar", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
		},
	}}
	start, known := runtimeStart(pod)
	require.True(t, known)
	require.Equal(t, later.Time, start)

	pod.Status.InitContainerStatuses = nil
	start, known = runtimeStart(pod)
	require.True(t, known)
	require.Equal(t, linkerFinishedAt.Add(-time.Hour), start)

	_, known = runtimeStart(&corev1.Pod{})
	require.False(t, known)
}

func TestInRepository(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	require.True(t, inRepository("registry.example:5000/team/cache"+digest, "registry.example:5000/team/cache:rev-tesla-t4"))
	require.False(t, inRepository("registry.example:5000/team/other"+digest, "registry.example:5000/team/cache:rev"))
	require.False(t, inRepository("evil.example/team/cache"+digest, "registry.example:5000/team/cache:rev"))
	require.False(t, inRepository("registry.example:5000/team/cache:rev", "registry.example:5000/team/cache:rev"), "only a digest names one image")
}

func TestCaptureControllerIgnoresPodWithoutVerifiedDeploymentOwner(t *testing.T) {
	harness := newCaptureHarness(t)
	pod := harness.capturePod(t, "user-created-pod", readyStatus(gpumodel.Decision{GPUModel: teslaT4, Identified: true}))
	pod.OwnerReferences = nil
	harness.addPod(t, pod)
	harness.reconcile(t, pod.Name)
	require.Empty(t, harness.captures(t))
	container, _ := harness.captureContainer(t, pod.Name)
	require.Nil(t, container)
}

// Only registry tokens need the token requester binding.
func TestCaptureControllerRemovesTokenRequesterBinding(t *testing.T) {
	for name, config := range map[string]string{
		"kernel cache disabled": `{"enabled":false}`,
		"no registry tokens":    `{"enabled":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			binding := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name:      registryauth.TokenRequesterRole,
					Namespace: "team",
					Labels:    map[string]string{registryauth.TokenRequesterManagedLabel: "true"},
				},
				RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: registryauth.TokenRequesterRole},
				Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "operator", Namespace: "localmodelcache"}},
			}
			service := optedInDeployment("service", "team")
			harness := newCaptureHarnessWithConfig(t, config, binding, service)
			_, err := harness.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(service)})
			require.NoError(t, err)
			require.True(t, apierrors.IsNotFound(harness.Get(t.Context(), client.ObjectKeyFromObject(binding), binding)))
		})
	}
}

// The webhook takes the opt-in annotations in any case, so the controller must too: it would else
// take away the registry access that the captures of these workloads need.
func TestCaptureControllerReadsTheOptInInAnyCase(t *testing.T) {
	for name, test := range map[string]struct {
		supported, capture string
		needsAccess        bool
	}{
		"opted in":             {supported: "True", needsAccess: true},
		"capture turned on":    {supported: "TRUE", capture: "True", needsAccess: true},
		"capture turned off":   {supported: "true", capture: "False"},
		"opted out":            {supported: "False"},
		"not a value it knows": {supported: "yes"},
	} {
		t.Run(name, func(t *testing.T) {
			service := optedInDeployment("service", "team")
			service.Spec.Template.Annotations[constants.KernelCacheSupportedAnnotationKey] = test.supported
			if test.capture != "" {
				service.Spec.Template.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = test.capture
			}
			binding := &rbacv1.RoleBinding{
				ObjectMeta: metav1.ObjectMeta{
					Name: registryauth.TokenRequesterRole, Namespace: "team",
					Labels: map[string]string{registryauth.TokenRequesterManagedLabel: "true"},
				},
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: registryauth.TokenRequesterRole},
			}
			harness := newCaptureHarnessWithConfig(t, `{"enabled":true,"defaultSidecarInjection":true,"registry":{"endpoint":"registry.example",`+
				`"auth":{"type":"serviceAccountToken","pushRoleRef":{"kind":"ClusterRole","name":"pusher"},"pullRoleRef":{"kind":"ClusterRole","name":"puller"}}}}`, binding, service)
			_, err := harness.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(service)})
			require.NoError(t, err)
			err = harness.Get(t.Context(), client.ObjectKeyFromObject(binding), binding)
			require.Equal(t, test.needsAccess, err == nil, "binding: %v", err)
			require.Equal(t, test.supported != "False" && test.supported != "yes", kernelCacheDeployment(service))
		})
	}
}

func TestTokenRequesterBindingRequestsEnqueueWorkloadsInNamespace(t *testing.T) {
	ctx := context.Background()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	notOptedIn := optedInDeployment("plain", "team")
	notOptedIn.Spec.Template.Annotations = nil
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		optedInDeployment("model", "team"),
		notOptedIn,
		optedInDeployment("other", "other"),
	).Build()
	r := &KernelCacheCaptureControllerReconciler{Client: c, Reader: c}

	requests := r.tokenRequesterBindingRequests(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: registryauth.TokenRequesterRole, Namespace: "team",
	}})
	require.Equal(t, []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: "team", Name: "model"}}}, requests)
}

// optedInDeployment returns a Deployment whose Pods opt into the kernel cache.
func optedInDeployment(name, namespace string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{constants.KernelCacheSupportedAnnotationKey: "true"},
		}}},
	}
}
