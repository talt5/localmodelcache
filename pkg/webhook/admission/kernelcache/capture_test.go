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

package kernelcache

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	"github.com/talt5/localmodelcache/pkg/kernelcache/captureconfig"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	cacheidentity "github.com/talt5/localmodelcache/pkg/kernelcache/identity"
	"github.com/talt5/localmodelcache/pkg/kernelcache/registryauth"
	"github.com/talt5/localmodelcache/pkg/kernelcache/reporter"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

func TestBuildRuntimeIdentityFactorsIncludesSupportedRuntimeConfigFactors(t *testing.T) {
	container := &corev1.Container{
		Image:   "registry.example/vllm:v0.28.0",
		Command: []string{"vllm", "--dtype", "bfloat16", "-tp", "2"},
		Args:    []string{"--max-model-len=4096", "--enforce-eager"},
		Env: []corev1.EnvVar{
			{Name: "VLLM_USE_AOT_COMPILE", Value: "true"},
			{Name: "VLLM_DISABLED_KERNELS", Value: "Marlin, ExLlama"},
			{Name: "VLLM_CACHE_ROOT", Value: "/tmp/vllm"},
			{Name: "VLLM_BATCH_INVARIANT", ValueFrom: &corev1.EnvVarSource{}},
		},
	}

	identityFactors := buildRuntimeIdentityFactors(&corev1.Pod{}, container, "hf://org/model", kernelcacheutil.BuiltInCacheFolders())
	require.Equal(t, map[string]string{
		cacheidentity.DTypeFactor:              "bfloat16",
		cacheidentity.TensorParallelSizeFactor: "2",
		cacheidentity.MaxModelLenFactor:        "4096",
		cacheidentity.EnforceEagerFactor:       "true",
		"env.VLLM_USE_AOT_COMPILE":             "true",
		"env.VLLM_DISABLED_KERNELS":            "ExLlama,Marlin",
	}, identityFactors.RuntimeConfigFactors)
}

// The webhook adds no container for the capture. It prepares the Pod for the one that the
// controller adds once the runtime is ready, and writes the plan into the linker.
func TestPrepareCapture(t *testing.T) {
	for _, tc := range []struct {
		name              string
		capture           *v1alpha1.KernelCacheCapture
		registryEndpoint  string
		wantContainerPath string
		wantTargetImage   string
	}{
		{
			name:              "uses the revision's target when there is no capture",
			registryEndpoint:  "registry.example:5000",
			wantContainerPath: "/cache/vllm",
			wantTargetImage:   "registry.example:5000/test/kernel-cache-qwen:",
		},
		{
			name: "uses capture overrides",
			capture: &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
				Spec: v1alpha1.KernelCacheCaptureSpec{
					SourceRef:   v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"},
					CachePaths:  []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/custom/vllm", OCIPath: "io.vllm.cache"}},
					TargetImage: "registry.example:5000/test/custom:v1",
				},
			},
			registryEndpoint:  "registry.example:5000",
			wantContainerPath: "/custom/vllm",
			wantTargetImage:   "registry.example:5000/test/custom:v1",
		},
		{
			name: "resolves omitted capture path from runtime environment",
			capture: &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
				Spec: v1alpha1.KernelCacheCaptureSpec{
					SourceRef:  v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"},
					CachePaths: []v1alpha1.KernelCachePath{{ContainerName: "vllm"}},
				},
			},
			registryEndpoint:  "registry.example:5000",
			wantContainerPath: "/cache/vllm",
			wantTargetImage:   "registry.example:5000/test/kernel-cache-qwen:",
		},
		{
			name: "uses default paths when capture only sets target image",
			capture: &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
				Spec: v1alpha1.KernelCacheCaptureSpec{
					SourceRef:   v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"},
					TargetImage: "registry.example:5000/test/custom:v1",
				},
			},
			wantContainerPath: "/cache/vllm",
			wantTargetImage:   "registry.example:5000/test/custom:v1",
		},
		{
			name: "uses default target image when capture only sets paths",
			capture: &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
				Spec: v1alpha1.KernelCacheCaptureSpec{
					SourceRef:  v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"},
					CachePaths: []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/custom/vllm", OCIPath: "io.vllm.cache"}},
				},
			},
			registryEndpoint:  "registry.example:5000",
			wantContainerPath: "/custom/vllm",
			wantTargetImage:   "registry.example:5000/test/kernel-cache-qwen:",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(captureTestScheme(t))
			if tc.capture != nil {
				builder.WithObjects(tc.capture)
			}
			mutator := &PodMutator{Client: builder.Build()}
			pod := captureTestPod()
			pod.Spec.ServiceAccountName = "runtime"
			cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: tc.registryEndpoint}}
			originalConfig := cfg.DeepCopy()
			originalEnv := append([]corev1.EnvVar(nil), pod.Spec.Containers[0].Env...)
			require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
			require.Equal(t, originalConfig, cfg)
			// The runtime's caches go into the captured path, and its own VLLM_CACHE_ROOT stays.
			require.Equal(t, append(originalEnv, runtimeCacheEnv(tc.wantContainerPath)...), pod.Spec.Containers[0].Env)
			require.Equal(t, "runtime", pod.Spec.ServiceAccountName)
			require.Len(t, pod.Spec.Containers, 1, "the Pod gets no capture container")
			require.Empty(t, pod.Spec.EphemeralContainers)
			require.NotContains(t, pod.Annotations, reporter.AccessSecretAnnotation)

			plan := capturePlan(t, pod)
			require.True(t, strings.HasPrefix(plan.TargetImage, tc.wantTargetImage), plan.TargetImage)
			require.Equal(t, tc.wantContainerPath, plan.CachePaths[0].ContainerPath)
			require.Equal(t, "io.vllm.cache", plan.CachePaths[0].OCIPath)
			require.NotEmpty(t, plan.RuntimeInfo.ModelURIHash)
			// The runtime writes its cache into a volume, which the capture container mounts.
			mount := pod.Spec.Containers[0].VolumeMounts[0]
			require.Equal(t, tc.wantContainerPath, mount.MountPath)
			require.Equal(t, []captureconfig.Volume{{Name: mount.Name}}, plan.Volumes)

			admitted := pod.DeepCopy()
			require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
			require.Equal(t, admitted, pod, "a second run changes nothing")
		})
	}
}

func TestPrepareCaptureUsesReplicaSetRevisionIdentity(t *testing.T) {
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).Build()}
	pod := captureTestPod()
	pod.Namespace = "team"
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"}}
	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))

	require.Equal(t, "registry.example:5000/team/kernel-cache-qwen:669889f77f", capturePlan(t, pod).TargetImage)
	for _, volume := range pod.Spec.Volumes {
		require.NotEqual(t, "mcv-reporter-access", volume.Name)
	}
}

// The capture container mounts the registry access, which the controller writes to a Secret of
// the Pod. Each Pod has its own: two GPU models can capture at once.
func TestPrepareCaptureConfiguresRegistryAccessForServiceAccountToken(t *testing.T) {
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).Build()}
	cfg := &kernelcacheconfig.KernelCacheConfig{
		MCVImage: "example/mcv:test",
		Registry: kernelcacheconfig.KernelCacheRegistryConfig{
			Endpoint: "registry.example:5000",
			Auth: kernelcacheconfig.KernelCacheRegistryAuth{
				Type:        kernelcacheconfig.KernelCacheRegistryAuthTypeServiceAccountToken,
				PushRoleRef: &kernelcacheconfig.KernelCacheRegistryRoleRef{Kind: "ClusterRole", Name: "registry-pusher"},
				PullRoleRef: &kernelcacheconfig.KernelCacheRegistryRoleRef{Kind: "ClusterRole", Name: "registry-puller"},
			},
		},
	}
	secrets := make([]string, 0, 2)
	for range 2 {
		pod := captureTestPod()
		require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
		secret := pod.Annotations[registryauth.AccessSecretAnnotation]
		require.True(t, strings.HasPrefix(secret, registryauth.AccessNamePrefix), secret)
		var registryVolume *corev1.Volume
		for index := range pod.Spec.Volumes {
			if pod.Spec.Volumes[index].Name == "mcv-registry-access" {
				registryVolume = &pod.Spec.Volumes[index]
			}
		}
		require.NotNil(t, registryVolume)
		require.Equal(t, secret, registryVolume.Projected.Sources[0].Secret.Name)
		require.True(t, *registryVolume.Projected.Sources[0].Secret.Optional, "the controller creates the Secret when the Pod captures")
		for _, mount := range pod.Spec.Containers[0].VolumeMounts {
			require.NotEqual(t, registryVolume.Name, mount.Name, "the runtime does not get the token")
		}
		secrets = append(secrets, secret)
	}
	require.NotEqual(t, secrets[0], secrets[1])
}

func TestPrepareCaptureSkipsPodWithoutReplicaSetRevision(t *testing.T) {
	pod := captureTestPod()
	delete(pod.Labels, "pod-template-hash")
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"}}
	mutator := &PodMutator{Client: fake.NewClientBuilder().Build()}

	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.False(t, hasCapturePlan(pod))
}

// The capture starts when the runtime is ready. A runtime that is ready as soon as it starts has
// compiled nothing yet. Any probe will do: the kubelet runs it.
func TestPrepareCaptureNeedsAProbeOfTheRuntime(t *testing.T) {
	exec := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: []string{"true"}}}}
	for name, test := range map[string]struct {
		readiness, startup *corev1.Probe
		err                string
	}{
		"HTTP readiness probe": {readiness: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8080)}}}},
		"exec readiness probe": {readiness: exec},
		"startup probe":        {startup: exec},
		"no probe":             {err: `container "vllm" needs a readinessProbe`},
	} {
		t.Run(name, func(t *testing.T) {
			pod := captureTestPod()
			pod.Spec.Containers[0].ReadinessProbe, pod.Spec.Containers[0].StartupProbe = test.readiness, test.startup
			cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"}}
			mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).Build()}
			err := mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil)
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				return
			}
			require.NoError(t, err)
			require.True(t, hasCapturePlan(pod))
		})
	}
}

// A cache made with a floating image fits no Pod, because no Pod can tell which image it got.
func TestPrepareCaptureSkipsFloatingImages(t *testing.T) {
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).Build()}
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"}}
	for _, image := range []string{"vllm/vllm-openai:latest", "vllm/vllm-openai"} {
		pod := captureTestPod()
		pod.Spec.Containers[0].Image = image
		err := mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil)
		require.ErrorContains(t, err, "names no version or digest", image)
	}
}

func captureTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	return scheme
}

func captureTestPod() *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "test",
			Labels:    map[string]string{constants.KernelCacheWorkloadLabelKey: "qwen", "pod-template-hash": "669889f77f"},
			Annotations: map[string]string{
				constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B",
			},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "vllm",
			Image: "vllm/vllm-openai:v0.23.0",
			Env:   []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}},
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8080)},
			}},
		}}},
	}
}

// capturePlan returns the capture plan in the Pod's linker.
func capturePlan(t *testing.T, pod *corev1.Pod) captureconfig.Plan {
	t.Helper()
	plan, found, err := captureconfig.PlanOf(pod)
	require.NoError(t, err)
	require.True(t, found, "the Pod has no capture plan")
	return plan
}

func hasCapturePlan(pod *corev1.Pod) bool {
	_, found, _ := captureconfig.PlanOf(pod)
	return found
}

func containerEnvValue(container corev1.Container, name string) string {
	for _, env := range container.Env {
		if env.Name == name {
			return env.Value
		}
	}
	return ""
}

func TestTerminalCaptureSkipsCaptureWithoutReadyCache(t *testing.T) {
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: "qwen",
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseComplete},
	}
	pod := captureTestPod()
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).WithObjects(capture).Build()}
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.False(t, hasCapturePlan(pod))
	require.Empty(t, pod.Spec.InitContainers)
}

func TestCaptureSkipsPodWithoutModelSource(t *testing.T) {
	pod := captureTestPod()
	delete(pod.Annotations, constants.KernelCacheModelURIAnnotationKey)
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	mutator := &PodMutator{Client: fake.NewClientBuilder().Build()}

	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.False(t, hasCapturePlan(pod))
}

func TestTerminalCaptureSkipsCaptureWithReadyCompatibilityCache(t *testing.T) {
	pod := captureTestPod()
	pod.Namespace = "team"
	pod.Spec.Containers[0].Image = "registry.example/vllm:v0.10"
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("matching", requested)
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "team"},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: "qwen",
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseComplete},
	}
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).WithObjects(&node, &cache, capture).Build()}
	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, kernelCacheMatchCompatibility, selection.matchType)

	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.False(t, hasCapturePlan(pod))
}

func TestTerminalCaptureSkipsCaptureWithReadyWorkloadCache(t *testing.T) {
	pod := captureTestPod()
	pod.Namespace = "team"
	pod.Spec.Containers[0].Image = "registry.example/vllm@sha256:" + strings.Repeat("b", 64)
	requested, err := identityForPod(pod, pod.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	cache := readyCache("matching", requested)
	node := kernelCacheNode("node-a", cache, v1alpha1.KernelCacheNodePreparationStateReady)
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "team"},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: "qwen",
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseComplete},
	}
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).WithObjects(&node, &cache, capture).Build()}
	selection, found, err := findOneSelection(t, mutator, pod, &kernelcacheconfig.KernelCacheConfig{ArtifactSecurity: kernelcacheconfig.KernelCacheArtifactSecurityConfig{Mode: "none"}})
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, kernelCacheMatchWorkload, selection.matchType)

	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.False(t, hasCapturePlan(pod))
}

// A complete capture is captured again when its cache does not fit the Pod anymore, such as after
// an upgrade that counts more of a runtime's settings, or when its KernelCache or the capture itself
// was deleted or is being deleted. A cache that fits only is not ready yet, and the Pod is left alone.
func TestCompleteCaptureIsPreparedAgainWhenItsCacheIsOutdated(t *testing.T) {
	newFixture := func() *podMutatorFixture {
		fixture := newPodMutatorFixture()
		fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
		fixture.pod.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)},
		}}
		return fixture
	}
	identified := newFixture().pod
	identified.Namespace = "team"
	identified.Labels[constants.KernelCacheWorkloadLabelKey] = "vllm"
	requested, err := identityForPod(identified, identified.Annotations[constants.KernelCacheModelURIAnnotationKey], kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	before := requested.DeepCopy()
	before.Footprints.CompatibilityFootprint = cacheidentity.HashStrings([]string{"before the upgrade"})
	ref := &v1alpha1.NamespacedName{Namespace: "team", Name: "vllm-cache"}
	kernelCache := func(deleting bool) client.Object {
		cache := &v1alpha1.KernelCache{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace}}
		if deleting {
			cache.Finalizers = []string{"test/keep"}
			cache.DeletionTimestamp = ptr.To(metav1.Now())
		}
		return cache
	}
	for name, test := range map[string]struct {
		identity    v1alpha1.KernelCacheIdentity
		ref         *v1alpha1.NamespacedName
		kernelCache client.Object
		manual      bool
		deleting    bool
		want        bool
	}{
		"the cache fits":                   {identity: requested, ref: ref, kernelCache: kernelCache(false)},
		"a capture that you made":          {identity: *before, ref: ref, kernelCache: kernelCache(false), manual: true},
		"the cache has no KernelCache yet": {identity: requested},
		"the cache does not fit":           {identity: *before, ref: ref, kernelCache: kernelCache(false), want: true},
		"its KernelCache was deleted":      {identity: requested, ref: ref, want: true},
		"its KernelCache is being deleted": {identity: requested, ref: ref, kernelCache: kernelCache(true), want: true},
		// Its Deployment was deleted and created again, and the image of the capture goes first.
		"the capture is being deleted":             {identity: requested, deleting: true, want: true},
		"a capture that you made is being deleted": {identity: requested, manual: true, deleting: true, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			capture := &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{
					Name: constants.KernelCacheCaptureRevisionName("vllm", "669889f77f", ""), Namespace: "team",
					Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
				},
				Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
					Kind: workload.KindDeployment, Name: "vllm",
				}},
				Status: v1alpha1.KernelCacheCaptureStatus{
					Phase:          v1alpha1.KernelCacheCapturePhaseComplete,
					Artifact:       &v1alpha1.KernelCacheArtifact{Identity: test.identity},
					KernelCacheRef: test.ref,
				},
			}
			if test.manual {
				capture.Labels = nil
			}
			if test.deleting {
				capture.Finalizers = []string{constants.KernelCacheImageFinalizer}
				capture.DeletionTimestamp = ptr.To(metav1.Now())
			}
			objects := []client.Object{capture}
			if test.kernelCache != nil {
				objects = append(objects, test.kernelCache)
			}
			fixture := newFixture()
			mutator := fixture.mutator(t, `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {"endpoint": "registry.example"}}`, objects...)

			response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))

			require.True(t, response.Allowed, response.Result)
			require.Empty(t, response.Warnings)
			// No cache fits the Pod, so it changes only when it captures.
			require.Equal(t, test.want, patchesSpec(response))
		})
	}
}

// A capture that failed for good leaves the Pods of its revision without a cache, and the webhook
// says so for each of them. After any other failure the next Pod captures again. That includes a
// capture that found no kernels: only a Pod that captures gets the variables that move the caches
// of the runtime into the cache path.
func TestFailedCaptureIsReportedOrTriedAgain(t *testing.T) {
	for reason, final := range map[string]bool{"NoKernels": false, "CaptureFailed": false, "CacheTooLarge": true, "CaptureRefused": true} {
		t.Run(reason, func(t *testing.T) {
			capture := &v1alpha1.KernelCacheCapture{
				ObjectMeta: metav1.ObjectMeta{
					Name: constants.KernelCacheCaptureRevisionName("vllm", "669889f77f", ""), Namespace: "team",
					Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"},
				},
				Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "vllm"}},
				Status: v1alpha1.KernelCacheCaptureStatus{
					Phase:      v1alpha1.KernelCacheCapturePhaseFailed,
					Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionFalse, Reason: reason, Message: "it did not work"}},
				},
			}
			fixture := newPodMutatorFixture()
			fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
			fixture.pod.Spec.Containers[0].ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8000)},
			}}
			mutator := fixture.mutator(t, `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {"endpoint": "registry.example"}}`, capture)

			response := mutator.Handle(t.Context(), podCreateRequest(t, fixture.pod))

			require.True(t, response.Allowed, response.Result)
			require.Equal(t, !final, patchesSpec(response))
			if !final {
				require.Empty(t, response.Warnings)
				return
			}
			require.Equal(t, []string{"kernel cache capture skipped: KernelCacheCapture " + capture.Name +
				" failed (" + reason + ": it did not work), and no other Pod captures until it is deleted"}, response.Warnings)
		})
	}
}

// The webhook and the controller compare a capture's artifact with the identity of the cache that
// a Pod's plan captures, which must be the identity that the Pod looks for.
func TestThePlanCapturesTheIdentityThatThePodLooksFor(t *testing.T) {
	pod := captureTestPod()
	pod.Spec.Containers[0].Args = []string{"--tensor-parallel-size", "2", "--max-loras", "4"}
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "VLLM_ATTENTION_BACKEND", Value: "FLASHINFER"})
	modelURI := pod.Annotations[constants.KernelCacheModelURIAnnotationKey]
	requested, err := identityForPod(pod, modelURI, kernelcacheutil.BuiltInCacheFolders())
	require.NoError(t, err)
	planned, err := runtimeInfoConfig(pod, &pod.Spec.Containers[0], modelURI, kernelcacheutil.BuiltInCacheFolders()).Identity(pod.Namespace, workload.KindDeployment, "qwen", &pod.Spec.Containers[0], nil)
	require.NoError(t, err)
	require.Equal(t, requested, planned)
}

func TestNonTerminalCaptureStillPreparesCapture(t *testing.T) {
	capture := &v1alpha1.KernelCacheCapture{
		ObjectMeta: metav1.ObjectMeta{Name: "qwen-kcc-669889f77f", Namespace: "test"},
		Spec: v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{
			Kind: workload.KindDeployment, Name: "qwen",
		}},
		Status: v1alpha1.KernelCacheCaptureStatus{Phase: v1alpha1.KernelCacheCapturePhaseCapturing},
	}
	pod := captureTestPod()
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).WithObjects(capture).Build()}
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, nil))
	require.True(t, hasCapturePlan(pod))
}

func TestCaptureFinished(t *testing.T) {
	for _, test := range []struct {
		name            string
		phase           v1alpha1.KernelCacheCapturePhase
		reason          string
		conditionStatus metav1.ConditionStatus
		generated       bool
		hasArtifact     bool
		wantFinished    bool
	}{
		{name: "complete without ready cache", phase: v1alpha1.KernelCacheCapturePhaseComplete, wantFinished: true},
		// The next Pod captures again: the runtime of the last one may have compiled nothing yet.
		{name: "unchanged", phase: v1alpha1.KernelCacheCapturePhaseUnchanged, generated: true},
		{name: "unchanged user capture", phase: v1alpha1.KernelCacheCapturePhaseUnchanged, wantFinished: true},
		{name: "failed without retry reason", phase: v1alpha1.KernelCacheCapturePhaseFailed, wantFinished: true},
		{name: "producer gone user capture", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerGone", wantFinished: true},
		{name: "producer gone with artifact", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerGone", generated: true, hasArtifact: true, wantFinished: true},
		{name: "producer gone generated capture", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerGone", generated: true},
		{name: "capture failed", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "CaptureFailed", generated: true},
		{name: "no kernels", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "NoKernels", generated: true},
		// Kubernetes would refuse the capture container of every Pod of the revision.
		{name: "capture refused", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "CaptureRefused", generated: true, wantFinished: true},
		// The capture of the next Pod would have it evicted as well.
		{name: "producer evicted", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerEvicted", generated: true, wantFinished: true},
		{name: "producer gone with ready condition", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerGone", conditionStatus: metav1.ConditionTrue, generated: true, wantFinished: true},
		{name: "producer gone with unknown condition", phase: v1alpha1.KernelCacheCapturePhaseFailed, reason: "ProducerGone", conditionStatus: metav1.ConditionUnknown, generated: true, wantFinished: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			capture := &v1alpha1.KernelCacheCapture{
				Status: v1alpha1.KernelCacheCaptureStatus{Phase: test.phase},
			}
			if test.generated {
				capture.Labels = map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}
			}
			if test.hasArtifact {
				capture.Status.Artifact = &v1alpha1.KernelCacheArtifact{}
			}
			if test.reason != "" {
				conditionStatus := metav1.ConditionFalse
				if test.conditionStatus != "" {
					conditionStatus = test.conditionStatus
				}
				capture.Status.Conditions = []metav1.Condition{{
					Type:   "Ready",
					Status: conditionStatus,
					Reason: test.reason,
				}}
			}
			require.Equal(t, test.wantFinished, captureFinished(capture))
		})
	}
	for _, phase := range []v1alpha1.KernelCacheCapturePhase{
		"",
		v1alpha1.KernelCacheCapturePhasePending,
		v1alpha1.KernelCacheCapturePhaseWaitingForWorkload,
		v1alpha1.KernelCacheCapturePhaseCapturing,
		v1alpha1.KernelCacheCapturePhasePushing,
	} {
		t.Run("non-terminal-"+string(phase), func(t *testing.T) {
			require.False(t, captureFinished(&v1alpha1.KernelCacheCapture{
				Status: v1alpha1.KernelCacheCaptureStatus{Phase: phase},
			}))
		})
	}
}

// A runtime that mounts a volume at its cache path keeps it. An ephemeral container cannot mount
// a folder of a volume, so the plan names the folder for the controller.
func TestCaptureMountUsesTheRuntimesMount(t *testing.T) {
	cachePath := v1alpha1.KernelCachePath{ContainerName: "main", ContainerPath: "/cache", OCIPath: "io.vllm.cache"}
	for name, test := range map[string]struct {
		mount corev1.VolumeMount
		want  captureconfig.Volume
		err   string
	}{
		"volume":               {mount: corev1.VolumeMount{Name: "existing", MountPath: "/cache"}, want: captureconfig.Volume{Name: "existing"}},
		"folder of a volume":   {mount: corev1.VolumeMount{Name: "existing", MountPath: "/cache", SubPath: "vllm"}, want: captureconfig.Volume{Name: "existing", SubPath: "vllm"}},
		"folder by expression": {mount: corev1.VolumeMount{Name: "existing", MountPath: "/cache", SubPathExpr: "$(POD_NAME)"}, err: "subPathExpr"},
		"read-only":            {mount: corev1.VolumeMount{Name: "existing", MountPath: "/cache", ReadOnly: true}, err: "read-only"},
		"overlapping parent":   {mount: corev1.VolumeMount{Name: "existing", MountPath: "/"}, err: "overlaps"},
		"another spelling":     {mount: corev1.VolumeMount{Name: "existing", MountPath: "/cache/"}, want: captureconfig.Volume{Name: "existing"}},
		"mount somewhere else": {mount: corev1.VolumeMount{Name: "existing", MountPath: "/data"}, want: captureconfig.Volume{Name: "kernel-cache-runtime-0"}},
	} {
		t.Run(name, func(t *testing.T) {
			podSpec := corev1.PodSpec{
				Volumes:    []corev1.Volume{{Name: "existing", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
				Containers: []corev1.Container{{Name: "main", VolumeMounts: []corev1.VolumeMount{test.mount}}},
			}
			volume, err := ensureCaptureMount(&podSpec, cachePath, kernelcacheutil.BuiltInCacheFolders())
			if test.err != "" {
				require.ErrorContains(t, err, test.err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.want, volume)
			if test.want.Name == "existing" {
				require.Len(t, podSpec.Volumes, 1)
				require.Len(t, podSpec.Containers[0].VolumeMounts, 1)
			}
		})
	}
}

// The capture reads the mounted path, so vLLM must write there whatever HOME is, and so must the
// other caches of the runtime.
func TestCaptureMountPinsVLLMCacheRoot(t *testing.T) {
	for _, tc := range []struct {
		name      string
		env       []corev1.EnvVar
		cachePath v1alpha1.KernelCachePath
		wantEnv   []corev1.EnvVar
	}{
		{
			name:      "sets the default path",
			cachePath: v1alpha1.KernelCachePath{ContainerName: "main", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"},
			wantEnv:   append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/var/cache/vllm"}}, runtimeCacheEnv("/var/cache/vllm")...),
		},
		{
			name:      "keeps the runtime's own value",
			env:       []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}},
			cachePath: v1alpha1.KernelCachePath{ContainerName: "main", ContainerPath: "/cache/vllm", OCIPath: "io.vllm.cache"},
			wantEnv:   append([]corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}}, runtimeCacheEnv("/cache/vllm")...),
		},
		{
			name:      "keeps the runtime's own CUDA cache",
			env:       []corev1.EnvVar{{Name: "CUDA_CACHE_PATH", Value: "/elsewhere/nv"}},
			cachePath: v1alpha1.KernelCachePath{ContainerName: "main", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"},
			wantEnv: append([]corev1.EnvVar{{Name: "CUDA_CACHE_PATH", Value: "/elsewhere/nv"}, {Name: "VLLM_CACHE_ROOT", Value: "/var/cache/vllm"}},
				runtimeCacheEnv("/var/cache/vllm")[1:]...),
		},
		{
			name:      "leaves a Triton cache alone",
			cachePath: v1alpha1.KernelCachePath{ContainerName: "main", ContainerPath: "/cache/triton", OCIPath: "io.triton.cache"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			podSpec := corev1.PodSpec{Containers: []corev1.Container{{Name: "main", Env: tc.env}}}
			_, err := ensureCaptureMount(&podSpec, tc.cachePath, kernelcacheutil.BuiltInCacheFolders())
			require.NoError(t, err)
			require.Equal(t, tc.wantEnv, podSpec.Containers[0].Env)
		})
	}
}

func TestDefaultCachePaths(t *testing.T) {
	for _, tc := range []struct {
		name         string
		container    corev1.Container
		wantVLLMPath string
	}{
		{
			name: "container uses environment values",
			container: corev1.Container{
				Name: "vllm",
				Env: []corev1.EnvVar{
					{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"},
					{Name: "TRITON_CACHE_DIR", Value: "/cache/triton"},
				},
			},
			wantVLLMPath: "/cache/vllm",
		},
		{
			name: "container uses fallbacks",
			container: corev1.Container{
				Name: "server",
			},
			wantVLLMPath: "/var/cache/vllm",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths, err := defaultCachePaths(&corev1.PodSpec{}, &tc.container)
			require.NoError(t, err)
			require.Equal(t, []v1alpha1.KernelCachePath{
				{ContainerName: tc.container.Name, ContainerPath: tc.wantVLLMPath, OCIPath: "io.vllm.cache"},
			}, paths)
		})
	}
}

// The capture's identity comes from the Pod as it was admitted. The webhook may already have
// pointed the runtime's caches into a cache that it mounted for another GPU model, and the Pods
// that look for this capture's cache do not have those variables when they look.
func TestPrepareCaptureTakesTheIdentityOfThePodAsAdmitted(t *testing.T) {
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"}}
	admitted := captureTestPod()
	pod := admitted.DeepCopy()
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, runtimeCacheEnv("/cache/vllm")...)
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(captureTestScheme(t)).Build()}

	require.NoError(t, mutator.prepareCapture(context.Background(), pod, cfg, podGPUs{}, nil, admitted))
	want := runtimeInfoConfig(admitted, &admitted.Spec.Containers[0], "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders())
	require.Equal(t, want.RuntimeEnvHash, capturePlan(t, pod).RuntimeInfo.RuntimeEnvHash)
	require.Equal(t, admitted.Spec.Containers[0].Image, capturePlan(t, pod).RuntimeInfo.RuntimeImage)
	require.NotEqual(t, runtimeInfoConfig(pod, &pod.Spec.Containers[0], "hf://Qwen/Qwen3-0.6B", kernelcacheutil.BuiltInCacheFolders()).RuntimeEnvHash, want.RuntimeEnvHash,
		"the variables would change the identity")
	require.Equal(t, captureTestPod(), admitted, "the Pod as admitted stays as it was")

	// A container that the admitted Pod lacks cannot have its identity.
	renamed := captureTestPod()
	renamed.Spec.Containers[0].Name = "other"
	require.ErrorContains(t, mutator.prepareCapture(context.Background(), captureTestPod(), cfg, podGPUs{}, nil, renamed), "was not in the Pod as admitted")
}
