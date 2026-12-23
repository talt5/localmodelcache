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
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/talt5/localmodelcache/pkg/apis/cache/v1alpha1"
	"github.com/talt5/localmodelcache/pkg/constants"
	kernelcacheutil "github.com/talt5/localmodelcache/pkg/kernelcache"
	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/workload"
)

// homeTestPod is a Pod to capture whose runtime container sets HOME and no VLLM_CACHE_ROOT.
func homeTestPod(home string, change func(spec *corev1.PodSpec, container *corev1.Container)) *corev1.Pod {
	pod := captureTestPod()
	pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "HOME", Value: home}}
	if change != nil {
		change(&pod.Spec, &pod.Spec.Containers[0])
	}
	return pod
}

func asRoot(spec *corev1.PodSpec, _ *corev1.Container) {
	spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](0)}
}

// withVolume mounts a volume of the Pod's own in the runtime container.
func withVolume(source corev1.VolumeSource, mounts ...corev1.VolumeMount) func(*corev1.PodSpec, *corev1.Container) {
	return func(spec *corev1.PodSpec, container *corev1.Container) {
		for _, mount := range mounts {
			spec.Volumes = append(spec.Volumes, corev1.Volume{Name: mount.Name, VolumeSource: source})
			container.VolumeMounts = append(container.VolumeMounts, mount)
		}
	}
}

var (
	emptyDir = corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}
	claim    = corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "models"}}
)

func TestHomeCacheOf(t *testing.T) {
	const followed = "/home/app/.cache/vllm"
	for name, test := range map[string]struct {
		home    string
		change  func(*corev1.PodSpec, *corev1.Container)
		path    string
		problem string
		parent  *corev1.VolumeMount
	}{
		"no HOME":       {change: func(_ *corev1.PodSpec, container *corev1.Container) { container.Env = nil }},
		"an empty HOME": {change: asRoot},
		"root":          {home: "/home/app", change: asRoot, path: followed},
		"root by the container, over the Pod's user": {home: "/home/app/", path: followed, change: func(spec *corev1.PodSpec, container *corev1.Container) {
			spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](1000)}
			container.SecurityContext = &corev1.SecurityContext{RunAsUser: ptr.To[int64](0)}
		}},
		"HOME is /": {home: "/", change: asRoot, path: "/.cache/vllm"},
		"the last HOME counts": {home: "/first", path: followed, change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			container.Env = append(container.Env, corev1.EnvVar{Name: "HOME", Value: "/home/app"})
		}},
		"the image's user is unknown": {home: "/home/app", path: followed, problem: "a mount there can make /home/app/.cache read-only for a user other than root"},
		"another user": {home: "/tmp", path: "/tmp/.cache/vllm", problem: "a mount there can make /tmp/.cache read-only for a user other than root", change: func(spec *corev1.PodSpec, _ *corev1.Container) {
			spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](1000)}
		}},
		"HOME from elsewhere": {problem: "cannot read a HOME", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			container.Env = []corev1.EnvVar{{Name: "HOME", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}}
		}},
		"HOME from a variable": {home: "/home/$(USER)", change: asRoot, problem: "cannot read a HOME"},
		"a relative HOME":      {home: "app", change: asRoot, problem: "not an absolute path"},
		"XDG_CACHE_HOME": {home: "/home/app", path: followed, problem: "XDG_CACHE_HOME", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			container.Env = append(container.Env, corev1.EnvVar{Name: "XDG_CACHE_HOME", Value: "/cache"})
		}},

		"a variable in the default path": {home: "/home/app", path: followed, problem: "its variable TILELANG_CACHE_DIR uses that path. Remove it, or have it use " + followed, change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			container.Env = append(container.Env, corev1.EnvVar{Name: "TILELANG_CACHE_DIR", Value: "/var/cache/vllm/tilelang"})
		}},
		"a command that names the default path": {home: "/home/app", path: followed, problem: "its command uses that path", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			container.Command, container.Args = []string{"sh", "-c"}, []string{"mkdir -p /var/cache/vllm/x && vllm serve"}
		}},
		"a volume at the default path": {home: "/home/app", path: followed, problem: "its volume kernels uses that path", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			withVolume(emptyDir, corev1.VolumeMount{Name: "kernels", MountPath: "/var/cache/vllm/"})(spec, container)
		}},
		"a volume above the default path": {home: "/home/app", path: followed, change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			withVolume(claim, corev1.VolumeMount{Name: "caches", MountPath: "/var/cache"})(spec, container)
		}},

		"a volume in .cache":         {home: "/home/app", path: followed, change: withVolume(claim, corev1.VolumeMount{Name: "hf", MountPath: "/home/app/.cache/huggingface"})},
		"a volume elsewhere in HOME": {home: "/home/app", path: followed, problem: "a mount there", change: withVolume(claim, corev1.VolumeMount{Name: "data", MountPath: "/home/app/data"})},
		"a volume with a like name":  {home: "/home/app", path: followed, problem: "a mount there", change: withVolume(emptyDir, corev1.VolumeMount{Name: "data", MountPath: "/home/app/.cache2/x"})},
		"a volume at the cache path": {home: "/home/app", path: followed, change: withVolume(emptyDir, corev1.VolumeMount{Name: "kernels", MountPath: followed + "/", SubPath: "vllm"})},
		"a volume in the cache path": {home: "/home/app", path: followed, problem: `volume "data" is mounted below ` + followed, change: withVolume(emptyDir, corev1.VolumeMount{Name: "data", MountPath: followed + "/triton"})},
		"a claim at the cache path":  {home: "/home/app", path: followed, problem: `volume "kernels" at ` + followed + " is not an emptyDir", change: withVolume(claim, corev1.VolumeMount{Name: "kernels", MountPath: followed})},
		"an emptyDir at .cache":      {home: "/home/app", path: followed, change: withVolume(emptyDir, corev1.VolumeMount{Name: "cache", MountPath: "/home/app/.cache"})},
		"a claim at .cache, for root": {home: "/home/app", path: followed, problem: "not an emptyDir", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			asRoot(spec, container)
			withVolume(claim, corev1.VolumeMount{Name: "cache", MountPath: "/home/app/.cache"})(spec, container)
		}},
		"a claim at HOME, and an emptyDir at .cache": {home: "/home/app", path: followed, change: func(spec *corev1.PodSpec, container *corev1.Container) {
			withVolume(emptyDir, corev1.VolumeMount{Name: "cache", MountPath: "/home/app/.cache"})(spec, container)
			withVolume(claim, corev1.VolumeMount{Name: "home", MountPath: "/home/app"})(spec, container)
		}},
		"a read-only emptyDir":           {home: "/home/app", path: followed, problem: "read-only", change: withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app", ReadOnly: true})},
		"an emptyDir with a subPathExpr": {home: "/home/app", path: followed, problem: "subPathExpr", change: withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app", SubPathExpr: "$(POD)"})},
		"a mount without its volume": {home: "/home/app", path: followed, problem: "not an emptyDir", change: func(_ *corev1.PodSpec, container *corev1.Container) {
			container.VolumeMounts = []corev1.VolumeMount{{Name: "home", MountPath: "/home/app"}}
		}},
		"an emptyDir at HOME": {
			home: "/home/app", path: followed, change: withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app"}),
			parent: &corev1.VolumeMount{Name: "home", MountPath: "/var/run/gkm/home-cache", SubPath: ".cache"},
		},
		"an emptyDir above HOME": {
			home: "/home/app", path: followed, change: withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/", SubPath: "homes"}),
			parent: &corev1.VolumeMount{Name: "home", MountPath: "/var/run/gkm/home-cache", SubPath: "homes/app/.cache"},
		},
		"an init container that fills HOME": {
			home: "/home/app", path: followed, problem: `init container "setup" also uses volume "home" at /home/app`,
			change: func(spec *corev1.PodSpec, container *corev1.Container) {
				withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app"})(spec, container)
				spec.InitContainers = []corev1.Container{{Name: "setup", VolumeMounts: []corev1.VolumeMount{{Name: "home", MountPath: "/work"}}}}
			},
		},
		"an init container that fills .cache": {
			home: "/home/app", path: followed,
			change: func(spec *corev1.PodSpec, container *corev1.Container) {
				withVolume(emptyDir, corev1.VolumeMount{Name: "cache", MountPath: "/home/app/.cache"})(spec, container)
				spec.InitContainers = []corev1.Container{{Name: "setup", VolumeMounts: []corev1.VolumeMount{{Name: "cache", MountPath: "/work"}}}}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := homeTestPod(test.home, test.change)
			got := homeCacheOf(&pod.Spec, &pod.Spec.Containers[0])
			require.Equal(t, test.path, got.path)
			require.Equal(t, test.parent, got.parent)
			if test.problem == "" {
				require.Empty(t, got.problem)
			} else {
				require.Contains(t, got.problem, test.problem)
			}
		})
	}
}

// requireCacheAt checks that the Pod has one volume for its kernel cache, at a path that all the
// runtime's variables point to.
func requireCacheAt(t *testing.T, pod *corev1.Pod, cachePath string) {
	t.Helper()
	container := pod.Spec.Containers[0]
	var mounts []string
	for _, mount := range container.VolumeMounts {
		if mount.Name == "kernel-cache-runtime-0" {
			mounts = append(mounts, mount.MountPath)
		}
	}
	require.Equal(t, []string{cachePath}, mounts)
	require.Equal(t, cachePath, containerEnvValue(container, "VLLM_CACHE_ROOT"))
	for _, env := range runtimeCacheEnv(cachePath) {
		require.Equal(t, env.Value, containerEnvValue(container, env.Name), env.Name)
	}
}

// HOME stays as it is, and only the cache path moves into it.
func TestCaptureFollowsHome(t *testing.T) {
	cfg := &kernelcacheconfig.KernelCacheConfig{MCVImage: "example/mcv:test", Registry: kernelcacheconfig.KernelCacheRegistryConfig{Endpoint: "registry.example"}}
	ownHome := withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app"})
	parent := corev1.VolumeMount{Name: "home", MountPath: "/var/run/gkm/home-cache", SubPath: ".cache"}
	oldPaths := []v1alpha1.KernelCachePath{{ContainerName: "vllm", ContainerPath: "/var/cache/vllm", OCIPath: "io.vllm.cache"}}
	explicit := func(root string) func(*corev1.PodSpec, *corev1.Container) {
		return func(spec *corev1.PodSpec, container *corev1.Container) {
			ownHome(spec, container)
			container.Env = append(container.Env, corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: root})
		}
	}
	for name, test := range map[string]struct {
		change  func(*corev1.PodSpec, *corev1.Container)
		capture *v1alpha1.KernelCacheCapture
		want    string
		parent  bool
	}{
		"root":                             {change: asRoot, want: "/home/app/.cache/vllm"},
		"an emptyDir at HOME":              {change: ownHome, want: "/home/app/.cache/vllm", parent: true},
		"a user that the image may set":    {want: "/var/cache/vllm"},
		"VLLM_CACHE_ROOT wins":             {change: explicit("/var/cache/vllm"), want: "/var/cache/vllm"},
		"VLLM_CACHE_ROOT elsewhere wins":   {change: explicit("/opt/kernels"), want: "/opt/kernels"},
		"VLLM_CACHE_ROOT at the same path": {change: explicit("/home/app/.cache/vllm"), want: "/home/app/.cache/vllm", parent: true},
		"a capture from before the upgrade": {
			change: asRoot, want: "/home/app/.cache/vllm",
			capture: &v1alpha1.KernelCacheCapture{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{constants.KernelCacheCaptureGeneratedLabelKey: "true"}}},
		},
		"a variable in the default path": {want: "/var/cache/vllm", change: func(spec *corev1.PodSpec, container *corev1.Container) {
			ownHome(spec, container)
			container.Env = append(container.Env, corev1.EnvVar{Name: "NEWLIB_CACHE_DIR", Value: "/var/cache/vllm/newlib"})
		}},
		"a containerPath that you set": {change: asRoot, want: "/var/cache/vllm", capture: &v1alpha1.KernelCacheCapture{}},
	} {
		t.Run(name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(captureTestScheme(t))
			if capture := test.capture; capture != nil {
				capture.Name, capture.Namespace = "qwen-kcc-669889f77f", "test"
				capture.Spec = v1alpha1.KernelCacheCaptureSpec{SourceRef: v1alpha1.KernelCacheSourceRef{Kind: workload.KindDeployment, Name: "qwen"}, CachePaths: oldPaths}
				builder = builder.WithObjects(capture)
			}
			pod := homeTestPod("/home/app", test.change)
			require.NoError(t, (&PodMutator{Client: builder.Build()}).prepareCapture(t.Context(), pod, cfg, podGPUs{}, nil, pod.DeepCopy()))

			requireCacheAt(t, pod, test.want)
			require.Equal(t, "/home/app", containerEnvValue(pod.Spec.Containers[0], "HOME"))
			plan := capturePlan(t, pod)
			require.Equal(t, test.want, plan.CachePaths[0].ContainerPath)
			require.Equal(t, "kernel-cache-runtime-0", plan.Volumes[0].Name, "never in the Pod's own volume")
			require.Equal(t, test.parent, len(pod.Spec.InitContainers[0].VolumeMounts) == 1)
			if test.parent {
				require.Equal(t, []corev1.VolumeMount{parent}, pod.Spec.InitContainers[0].VolumeMounts)
			}
		})
	}
}

// A VLLM_CACHE_ROOT in HOME needs a HOME that can hold it as well.
func TestCacheRootInAClaimAtHomeIsRefused(t *testing.T) {
	const root = "/home/app/.cache/vllm"
	pod := homeTestPod("/home/app", withVolume(claim, corev1.VolumeMount{Name: "home", MountPath: "/home/app"}))
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: "VLLM_CACHE_ROOT", Value: root})
	cachePath := v1alpha1.KernelCachePath{ContainerName: "vllm", ContainerPath: root, OCIPath: "io.vllm.cache"}
	_, err := ensureCaptureMount(&pod.Spec, cachePath, kernelcacheutil.BuiltInCacheFolders())
	require.ErrorContains(t, err, `overlaps mount "/home/app"`)
	_, err = ensureKernelCacheTargetMount(&pod.Spec, &pod.Spec.Containers[0], cachePath)
	require.ErrorContains(t, err, `overlaps mount "/home/app"`)
}

// Only vLLM's cache follows HOME: the webhook sets no variable for a cache path of Triton.
func TestTritonCachePathStays(t *testing.T) {
	pod := homeTestPod("/home/app", asRoot)
	for ociPath, want := range map[string]string{"": "/home/app/.cache/vllm", "io.vllm.cache": "/home/app/.cache/vllm", "io.triton.cache": "/var/cache/vllm"} {
		got, err := resolveCachePath(&pod.Spec, &pod.Spec.Containers[0], v1alpha1.KernelCachePath{OCIPath: ociPath})
		require.NoError(t, err)
		require.Equal(t, want, got, ociPath)
	}
}

// A cache stays at the path that it was captured with. One that was captured in HOME goes to the
// default path in a Pod whose HOME cannot hold it.
func TestCacheIsMountedInAHomeThatCanHoldIt(t *testing.T) {
	ownHome := withVolume(emptyDir, corev1.VolumeMount{Name: "home", MountPath: "/home/app"})
	for name, test := range map[string]struct {
		change   func(*corev1.PodSpec, *corev1.Container)
		recorded string
		want     string
		parent   bool
	}{
		"captured before the upgrade":          {change: asRoot, recorded: "/var/cache/vllm", want: "/var/cache/vllm"},
		"captured in HOME":                     {change: asRoot, recorded: "/home/app/.cache/vllm", want: "/home/app/.cache/vllm"},
		"captured in an emptyDir at HOME":      {change: ownHome, recorded: "/home/app/.cache/vllm", want: "/home/app/.cache/vllm", parent: true},
		"captured in HOME, without the volume": {recorded: "/home/app/.cache/vllm", want: "/var/cache/vllm"},
		"captured in HOME, now a claim":        {change: withVolume(claim, corev1.VolumeMount{Name: "home", MountPath: "/home/app"}), recorded: "/home/app/.cache/vllm", want: "/var/cache/vllm"},
		"a path of its own":                    {recorded: "/opt/kernels", want: "/opt/kernels"},
		"no path":                              {recorded: "", want: "/var/cache/vllm"},
	} {
		t.Run(name, func(t *testing.T) {
			pod := homeTestPod("/home/app", test.change)
			cache := func(gpu string) *v1alpha1.KernelCache {
				return &v1alpha1.KernelCache{
					ObjectMeta: metav1.ObjectMeta{Name: "cache-" + gpu, Namespace: "test"},
					Spec: v1alpha1.KernelCacheSpec{Artifact: v1alpha1.KernelCacheArtifact{
						ImageReference: "registry.example/" + gpu + "@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
						GPUModel:       gpu,
						CachePaths:     []v1alpha1.KernelCachePath{{ContainerPath: test.recorded, OCIPath: "io.vllm.cache"}},
					}},
				}
			}
			require.NoError(t, injectKernelCacheMount(pod, cache("a"), &kernelcacheconfig.KernelCacheConfig{}))
			// The cache of another GPU model goes to the same volume, wherever it was captured.
			other := cache("b")
			other.Spec.Artifact.CachePaths[0].ContainerPath = "/var/cache/vllm"
			require.NoError(t, injectKernelCacheMount(pod, other, &kernelcacheconfig.KernelCacheConfig{}))

			requireCacheAt(t, pod, test.want)
			linker := pod.Spec.InitContainers[0]
			require.Contains(t, linker.VolumeMounts, corev1.VolumeMount{Name: "kernel-cache-runtime-0", MountPath: test.want})
			mount := corev1.VolumeMount{Name: "home", MountPath: "/var/run/gkm/home-cache", SubPath: ".cache"}
			if test.parent {
				require.Contains(t, linker.VolumeMounts, mount)
			} else {
				require.NotContains(t, linker.VolumeMounts, mount)
			}

			// A capture for a third model takes what is there.
			before := pod.DeepCopy()
			volume, err := ensureCaptureMount(&pod.Spec, v1alpha1.KernelCachePath{ContainerName: "vllm", ContainerPath: test.want, OCIPath: "io.vllm.cache"}, kernelcacheutil.BuiltInCacheFolders())
			require.NoError(t, err)
			require.Equal(t, "kernel-cache-runtime-0", volume.Name)
			require.Equal(t, before, pod)
		})
	}
}

// The owner of a workload with a volume at HOME learns why its cache path does not follow, and how it
// can. Without a volume there, the default path is as good, and there is nothing to do.
func TestPodMutatorSaysWhyTheCacheDoesNotFollowHome(t *testing.T) {
	const registry = `{"enabled": true, "artifactSecurity": {"mode": "none"}, "registry": {"endpoint": "registry.example"}}`
	warning := func(problem string) []string {
		return []string{`kernel cache: container "vllm" sets HOME, but its cache path stays /var/cache/vllm: ` + problem +
			`. To keep it there without this warning, set VLLM_CACHE_ROOT to /var/cache/vllm`}
	}
	home := corev1.EnvVar{Name: "HOME", Value: "/tmp"}
	xdg := corev1.EnvVar{Name: "XDG_CACHE_HOME", Value: "/tmp/caches"}
	inDefault := corev1.EnvVar{Name: "CUDA_CACHE_PATH", Value: "/var/cache/vllm/nv"}
	claimAt := func(mountPath string) func(*corev1.PodSpec, *corev1.Container) {
		return withVolume(claim, corev1.VolumeMount{Name: "home", MountPath: mountPath})
	}
	notEmptyDir := func(mountPath string) []string {
		return warning(`volume "home" at ` + mountPath + ` is not an emptyDir. Mount an emptyDir at /tmp/.cache`)
	}
	for name, test := range map[string]struct {
		env     []corev1.EnvVar
		change  func(*corev1.PodSpec, *corev1.Container)
		capture bool
		want    []string
	}{
		"HOME": {env: []corev1.EnvVar{home}, capture: true},
		"HOME, for another user": {env: []corev1.EnvVar{home}, capture: true, change: func(spec *corev1.PodSpec, _ *corev1.Container) {
			spec.SecurityContext = &corev1.PodSecurityContext{RunAsUser: ptr.To[int64](1000)}
		}},
		"HOME, for root":                       {env: []corev1.EnvVar{home}, change: asRoot, capture: true},
		"HOME and VLLM_CACHE_ROOT":             {env: []corev1.EnvVar{home, {Name: "VLLM_CACHE_ROOT", Value: "/var/cache/vllm"}}, change: claimAt("/tmp"), capture: true},
		"HOME and XDG_CACHE_HOME":              {env: []corev1.EnvVar{home, xdg}, capture: true},
		"HOME and a variable in the old path":  {env: []corev1.EnvVar{home, inDefault}, capture: true},
		"no HOME":                              {capture: true},
		"HOME, without a cache":                {env: []corev1.EnvVar{home}, change: claimAt("/tmp")},
		"a volume beside HOME":                 {env: []corev1.EnvVar{home}, change: claimAt("/tmp/data"), capture: true},
		"a claim at HOME":                      {env: []corev1.EnvVar{home}, change: claimAt("/tmp"), capture: true, want: notEmptyDir("/tmp")},
		"a claim above HOME":                   {env: []corev1.EnvVar{{Name: "HOME", Value: "/srv/app"}}, change: claimAt("/srv"), capture: true, want: warning(`volume "home" at /srv is not an emptyDir. Mount an emptyDir at /srv/app/.cache`)},
		"a claim at .cache":                    {env: []corev1.EnvVar{home}, change: claimAt("/tmp/.cache"), capture: true, want: notEmptyDir("/tmp/.cache")},
		"a claim in the cache path":            {env: []corev1.EnvVar{home}, change: claimAt("/tmp/.cache/vllm/triton"), capture: true, want: warning(`volume "home" is mounted below /tmp/.cache/vllm`)},
		"a volume at HOME, and XDG_CACHE_HOME": {env: []corev1.EnvVar{home, xdg}, change: claimAt("/tmp"), capture: true, want: warning("the container also sets XDG_CACHE_HOME, which vLLM prefers to HOME")},
		"HOME from another variable":           {env: []corev1.EnvVar{{Name: "HOME", Value: "/home/$(USER)"}}, capture: true, want: warning("the webhook cannot read a HOME that comes from elsewhere. Set it to a plain path")},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newPodMutatorFixture()
			container := &fixture.pod.Spec.Containers[0]
			container.Env = test.env
			container.ReadinessProbe = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromInt32(8000)}}}
			if test.capture {
				fixture.pod.Annotations[constants.KernelCacheSidecarInjectionAnnotationKey] = "true"
			}
			if test.change != nil {
				test.change(&fixture.pod.Spec, container)
			}
			response := fixture.mutator(t, registry, []client.Object{}...).Handle(t.Context(), podCreateRequest(t, fixture.pod))
			require.True(t, response.Allowed, response.Result)
			require.Equal(t, test.capture, patchesSpec(response))
			require.Equal(t, test.want, response.Warnings)
		})
	}
}
