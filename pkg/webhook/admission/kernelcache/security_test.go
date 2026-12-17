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
	"context"
	"slices"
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
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
)

// The injected containers pass the restricted Pod Security Standard, and run as the runtime's
// user so that they can read what it writes.
func TestInjectedSecurityContext(t *testing.T) {
	restricted := &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
	require.Equal(t, restricted, injectedSecurityContext(&corev1.Container{}))

	runtime := &corev1.Container{SecurityContext: &corev1.SecurityContext{
		RunAsUser:      ptr.To[int64](1000),
		RunAsGroup:     ptr.To[int64](2000),
		RunAsNonRoot:   ptr.To(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		Privileged:     ptr.To(true),
	}}
	got := injectedSecurityContext(runtime)
	require.Equal(t, ptr.To[int64](1000), got.RunAsUser)
	require.Equal(t, ptr.To[int64](2000), got.RunAsGroup)
	require.Equal(t, ptr.To(true), got.RunAsNonRoot)
	require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, got.SeccompProfile.Type)
	require.Nil(t, got.Privileged, "only the identity of the runtime is copied")
	require.Equal(t, restricted.Capabilities, got.Capabilities)
	require.Equal(t, ptr.To(false), got.AllowPrivilegeEscalation)
}

func TestAssignsUserIDsOnOpenShift(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	mutator := &PodMutator{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "openshift", Annotations: map[string]string{openShiftUIDRangeAnnotation: "1000660000/10000"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"}},
	).Build()}
	require.True(t, mutator.assignsUserIDs(context.Background(), "openshift"))
	require.False(t, mutator.assignsUserIDs(context.Background(), "kubernetes"))
	require.True(t, mutator.assignsUserIDs(context.Background(), "unknown"), "without the namespace, the webhook leaves the user to the platform")
}

// The sidecar reads what the runtime writes, which a runtime that runs as root keeps to itself.
func TestSidecarRunsAsTheRuntimeUser(t *testing.T) {
	tests := []struct {
		name          string
		namespace     map[string]string
		podUser       *int64
		containerUser *int64
		want          *int64
	}{
		{name: "root runtime", want: ptr.To[int64](0)},
		// The Pod's user applies to the sidecar as well.
		{name: "Pod user", podUser: ptr.To[int64](1000)},
		{name: "runtime container user", containerUser: ptr.To[int64](1000), want: ptr.To[int64](1000)},
		{name: "OpenShift assigns the user", namespace: map[string]string{openShiftUIDRangeAnnotation: "1000660000/10000"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			mutator := &PodMutator{Client: securityTestClient(t, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "test", Annotations: test.namespace}})}
			pod := securityTestPod("vllm/vllm-openai:v0.23.0")
			pod.Spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: test.podUser}
			pod.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{RunAsUser: test.containerUser}
			require.NoError(t, mutator.injectMCVSidecar(context.Background(), pod, securityTestConfig(), podGPUs{}, nil))
			require.Len(t, pod.Spec.Containers, 2)
			sidecar := pod.Spec.Containers[1].SecurityContext
			require.Equal(t, test.want, sidecar.RunAsUser)
			require.Equal(t, ptr.To(false), sidecar.AllowPrivilegeEscalation)
		})
	}
}

// A cache made with a floating image fits no Pod, because no Pod can tell which image it got.
func TestSidecarSkipsFloatingImages(t *testing.T) {
	mutator := &PodMutator{Client: securityTestClient(t)}
	for _, image := range []string{"vllm/vllm-openai:latest", "vllm/vllm-openai"} {
		err := mutator.injectMCVSidecar(context.Background(), securityTestPod(image), securityTestConfig(), podGPUs{}, nil)
		require.ErrorContains(t, err, "names no version or digest", image)
	}
}

func TestReadinessProbeConfigCarriesProbeSettings(t *testing.T) {
	container := &corev1.Container{
		Name: "vllm",
		ReadinessProbe: &corev1.Probe{
			ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
				Path:        "/health",
				Port:        intstr.FromInt(8000),
				HTTPHeaders: []corev1.HTTPHeader{{Name: "Authorization", Value: "Bearer key"}},
			}},
			TimeoutSeconds: 10,
			PeriodSeconds:  5,
		},
		StartupProbe: &corev1.Probe{PeriodSeconds: 10, FailureThreshold: 90},
	}
	config, err := readinessProbeConfig(container, 600)
	require.NoError(t, err)
	require.Equal(t, int64(10), config.ProbeTimeoutSeconds)
	require.Equal(t, int64(905), config.MCVCaptureReadinessTimeoutSeconds, "the startup probe's budget and one period")
	require.Len(t, config.HTTPHeaders, 1)
	require.Equal(t, "Bearer key", config.HTTPHeaders[0].Value)

	container.StartupProbe = nil
	config, err = readinessProbeConfig(container, 600)
	require.NoError(t, err)
	require.Equal(t, int64(600), config.MCVCaptureReadinessTimeoutSeconds)
}

// The linker would replace the content of the Pod's own volume with links into the cache.
func TestKernelCacheMountLeavesOtherVolumesAlone(t *testing.T) {
	for name, source := range map[string]corev1.VolumeSource{
		"persistent volume": {PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "data"}},
		"empty dir":         {EmptyDir: &corev1.EmptyDirVolumeSource{}},
	} {
		t.Run(name, func(t *testing.T) {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "model-pod", Namespace: "team"},
				Spec: corev1.PodSpec{
					Volumes: []corev1.Volume{{Name: "cache", VolumeSource: source}},
					Containers: []corev1.Container{{
						Name:            "vllm",
						VolumeMounts:    []corev1.VolumeMount{{Name: "cache", MountPath: "/var/cache/vllm"}},
						SecurityContext: &corev1.SecurityContext{RunAsUser: ptr.To[int64](1000)},
					}},
				},
			}
			cache := &v1alpha1.KernelCache{
				ObjectMeta: metav1.ObjectMeta{Name: "cache", Namespace: "team"},
				Spec: v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{
					ImageReference: "registry.example/cache@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					CachePaths:     []v1alpha1.KernelCachePath{{OCIPath: "io.vllm.cache"}},
				}},
			}
			err := injectKernelCacheMount(pod, cache, &kernelcacheconfig.KernelCacheConfig{})
			if source.EmptyDir != nil {
				require.NoError(t, err)
				// The runtime adds to what the linker creates, so the linker runs as its user.
				linker := pod.Spec.InitContainers[slices.IndexFunc(pod.Spec.InitContainers, func(c corev1.Container) bool { return c.Name == kernelCacheLinkerName })]
				require.Equal(t, ptr.To[int64](1000), linker.SecurityContext.RunAsUser)
				require.Equal(t, ptr.To(false), linker.SecurityContext.AllowPrivilegeEscalation)
				return
			}
			require.ErrorContains(t, err, "not an emptyDir")
		})
	}
}

func TestParseAnnotationBool(t *testing.T) {
	for value, want := range map[string][2]bool{
		"true": {true, true}, "True": {true, true}, "TRUE": {true, true},
		"false": {false, true}, "False": {false, true}, "": {false, true},
		"yes": {false, false}, "1": {false, false},
	} {
		got, valid := parseAnnotationBool(map[string]string{"key": value}, "key")
		require.Equal(t, want, [2]bool{got, valid}, value)
	}
}

func securityTestClient(t *testing.T, objects ...*corev1.Namespace) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, v1alpha1.AddToScheme(scheme))
	builder := fake.NewClientBuilder().WithScheme(scheme)
	for _, object := range objects {
		builder.WithObjects(object)
	}
	return builder.Build()
}

func securityTestPod(image string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   "test",
			Labels:      map[string]string{constants.KernelCacheWorkloadLabelKey: "qwen", "pod-template-hash": "669889f77f"},
			Annotations: map[string]string{constants.KernelCacheModelURIAnnotationKey: "hf://Qwen/Qwen3-0.6B"},
		},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name:  "vllm",
			Image: image,
			Env:   []corev1.EnvVar{{Name: "VLLM_CACHE_ROOT", Value: "/cache/vllm"}},
			ReadinessProbe: &corev1.Probe{ProbeHandler: corev1.ProbeHandler{
				HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt(8080)},
			}},
		}}},
	}
}

func securityTestConfig() *kernelcacheconfig.KernelCacheConfig {
	return &kernelcacheconfig.KernelCacheConfig{
		MCVImage: "example/mcv:test",
		Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example:5000"},
	}
}
