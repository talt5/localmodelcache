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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/utils/ptr"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
)

const (
	kernelCacheLinkerName = gpumodel.LinkerContainerName

	// kernelCacheLinkerCopyLimit is the size up to which the linker copies a file instead of
	// linking it, in the units of find -size.
	kernelCacheLinkerCopyLimit = "-1025k"

	// The linker reads what the webhook knows about the Pod's GPU from its environment.
	linkerGPURequestedEnv   = "KERNEL_CACHE_GPU_REQUESTED"
	linkerMIGProfileEnv     = "KERNEL_CACHE_MIG_PROFILE"
	linkerDecisionFileEnv   = "KERNEL_CACHE_DECISION_FILE"
	linkerDriverRootEnv     = "KERNEL_CACHE_DRIVER_ROOT"
	linkerTerminationLogEnv = "KERNEL_CACHE_TERMINATION_LOG"
	// sidecarDecisionFileEnv tells the capture sidecar where the linker's decision is.
	sidecarDecisionFileEnv = "MCV_LINKER_DECISION_FILE"

	// kernelCacheLinkerScript finds the GPU model of the node and links the one cache that was
	// made for it. Each cache path is four arguments: the cache's GPU model, its namespace and
	// name, the folder in its image and the folder that the runtime reads. The script reports a
	// gpumodel.Decision, and finds the model as gpumodel.Detect does. It never fails over a cache
	// that does not fit: the Pod starts without it.
	kernelCacheLinkerScript = "set -euf\nroot=\"${KERNEL_CACHE_DRIVER_ROOT:-/proc/driver/nvidia}\"\nwords() { echo $1; }\nmodel=\"\"\nproblem=\"\"\ngpus=0\nfor id in $(ls \"$root/gpus\" 2>/dev/null); do\n    name=\"Unknown\"\n    excluded=\"\"\n    while IFS= read -r line; do\n        case \"$line\" in\n        \"Model:\"*) name=\"$(words \"${line#*:}\")\" ;;\n        \"GPU Excluded:\"*) excluded=\"$(words \"${line#*:}\")\" ;;\n        esac\n    done <\"$root/gpus/$id/information\" || name=\"Unknown\"\n    [ \"$excluded\" != \"Yes\" ] || continue\n    gpus=$((gpus + 1))\n    case \"$name\" in\n    \"\" | \"Unknown\" | *[\\\"\\\\]*) problem=\"the NVIDIA driver does not name the GPU\" ;;\n    esac\n    if [ -n \"$model\" ] && [ \"$model\" != \"$name\" ]; then\n        problem=\"the node has several GPU models, and nothing tells which one the Pod got\"\n    fi\n    model=\"$name\"\ndone\nif [ \"$gpus\" -eq 0 ] && [ \"${KERNEL_CACHE_GPU_REQUESTED:-}\" = \"true\" ]; then\n    problem=\"the Pod requests an NVIDIA GPU, but the linker cannot read its model below $root\"\nfi\nif [ -n \"${KERNEL_CACHE_MIG_PROFILE:-}\" ]; then\n    [ -z \"$model\" ] || model=\"$model MIG $KERNEL_CACHE_MIG_PROFILE\"\nelif [ \"$gpus\" -gt 0 ]; then\n    sliced=0\n    for id in $(ls \"$root/capabilities\" 2>/dev/null); do\n        case \"$(words \"$(ls \"$root/capabilities/$id/mig\" 2>/dev/null)\")\" in\n        *gi[0-9]*) sliced=$((sliced + 1)) ;;\n        esac\n    done\n    if [ \"$sliced\" -ge \"$gpus\" ]; then\n        problem=\"the Pod got a MIG slice, and its resources do not name the profile\"\n    fi\n[ -z \"$problem\" ] || model=\"\"\necho \"kernel-cache-linker: GPU model: ${model:-none${problem:+, $problem}}\"\n\nloaded=\"\"\noffered=\"\"\nmissing=\"\"\nwhile [ \"$#\" -gt 0 ]; do\n    made_for=\"$1\"\n    cache=\"$2\"\n    source=\"$3\"\n    target=\"$4\"\n    shift 4\n    if [ -n \"$problem\" ] || [ \"$made_for\" != \"$model\" ]; then\n        echo \"kernel-cache-linker: skipped $cache: made for ${made_for:-no NVIDIA GPU}\"\n        case \", $offered, \" in\n        *\", ${made_for:-nodes without an NVIDIA GPU}, \"*) ;;\n        *) offered=\"$offered${offered:+, }${made_for:-nodes without an NVIDIA GPU}\" ;;\n        esac\n        continue\n    fi\n    echo \"kernel-cache-linker: linking $source to $target\"\n    if [ ! -d \"$source\" ]; then\n        # The Pod starts without this cache rather than not at all.\n        echo \"kernel-cache-linker: skipped $target: the cache image has no $source\" >&2\n        missing=\"the image of kernel cache $cache has no $source\"\n        continue\n    fi\n    mkdir -p \"$target\"\n    # -f: after a node reboot the links of the first run are still there.\n    cp -srf \"$source\"/. \"$target\"/\n    # Runtimes open their lock and log files for writing, which a link into the read-only\n    # image volume refuses (EROFS). They create them again on demand.\n    find \"$target\" -type l \\( -name '*.lock' -o -name '*.log' \\) -exec rm -f {} +\n    # Runtimes also rewrite some small files in place, such as vLLM's index of its compiled\n    # graphs. They get copies of the small files; the large ones stay linked.\n    (cd \"$source\" && find . -type f ! -name '*.lock' ! -name '*.log'" + kernelCacheLinkerCopyLimit + ` \
        -exec cp --remove-destination --parents -t "$target" {} +)
    # The runtime can run as another user than the linker: it must still add and rewrite
    # files. Files that the runtime wrote before a node reboot are not the linker's to change.
    find "$target" \( -type d -o -type f \) -exec chmod a+rwX {} + 2>/dev/null || true
    loaded="$cache"
    echo "kernel-cache-linker: completed $target"
done

message=""
if [ -n "$problem" ]; then
    message="$problem"
elif [ -z "$loaded" ] && [ -n "$missing" ]; then
    message="$missing"
elif [ -z "$loaded" ] && [ -n "$offered" ]; then
    message="no kernel cache for ${model:-nodes without an NVIDIA GPU}; the mounted caches are for $offered"
fi
identified=true
[ -z "$problem" ] || identified=false
decision="{\"gpuModel\":\"$model\",\"identified\":$identified,\"kernelCache\":\"$loaded\",\"message\":\"$message\"}"
echo "kernel-cache-linker: $decision"
for file in "${KERNEL_CACHE_DECISION_FILE:-}" "${KERNEL_CACHE_TERMINATION_LOG:-/dev/termination-log}"; do
    [ -z "$file" ] || echo "$decision" >"$file" || true
done`

	// The linker leaves its decision in a volume that it shares with the capture sidecar.
	linkerDecisionVolumeName = "kernel-cache-decision"
	linkerDecisionMountPath  = "/var/run/kernel-cache-decision"
	linkerDecisionFile       = linkerDecisionMountPath + "/decision.json"
)

// newLinker returns the init container that loads the cache of the node's GPU model. The args of
// each cache path follow the script's name.
func newLinker(runtime *corev1.Container, cfg *kernelcacheconfig.KernelCacheConfig) corev1.Container {
	linker := corev1.Container{
		Name:            kernelCacheLinkerName,
		Image:           kernelCacheLinkerImage(cfg),
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"/bin/sh", "-c"},
		Args:            []string{kernelCacheLinkerScript, kernelCacheLinkerName},
		// A namespace with a ResourceQuota refuses Pods with a container that sets none. The
		// linker only creates links. It asks for no GPU, so it changes nothing for the scheduler.
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("10m"), corev1.ResourceMemory: resource.MustParse("32Mi")},
			Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
		},
		SecurityContext: injectedSecurityContext(runtime),
	}
	request := gpumodel.RequestOf(runtime)
	if request.NVIDIA {
		linker.Env = append(linker.Env, corev1.EnvVar{Name: linkerGPURequestedEnv, Value: "true"})
	}
	if request.MIGProfile != "" {
		linker.Env = append(linker.Env, corev1.EnvVar{Name: linkerMIGProfileEnv, Value: request.MIGProfile})
	}
	return linker
}

// ensureLinker returns the Pod's linker, and adds it before the other init containers when the
// Pod has none.
func ensureLinker(pod *corev1.Pod, runtime *corev1.Container, cfg *kernelcacheconfig.KernelCacheConfig) *corev1.Container {
	if findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName) < 0 {
		pod.Spec.InitContainers = append([]corev1.Container{newLinker(runtime, cfg)}, pod.Spec.InitContainers...)
	}
	return &pod.Spec.InitContainers[findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName)]
}

// shareDecision lets the capture sidecar read what the linker decided: it captures only on a GPU
// model that the linker knows and has no cache for.
func shareDecision(pod *corev1.Pod, linker, sidecar *corev1.Container) error {
	if err := addKernelCacheVolume(&pod.Spec, corev1.Volume{
		Name:         linkerDecisionVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}); err != nil {
		return err
	}
	mount := corev1.VolumeMount{Name: linkerDecisionVolumeName, MountPath: linkerDecisionMountPath}
	if err := addKernelCacheVolumeMount(linker, mount, false); err != nil {
		return err
	}
	if err := addKernelCacheVolumeMount(sidecar, mount, true); err != nil {
		return err
	}
	linker.Env = append(linker.Env, corev1.EnvVar{Name: linkerDecisionFileEnv, Value: linkerDecisionFile})
	sidecar.Env = append(sidecar.Env, corev1.EnvVar{Name: sidecarDecisionFileEnv, Value: linkerDecisionFile})
	return nil
}

// setLinkerUser names a user for the linker of a Pod that must run as non-root when neither the
// Pod nor the platform does: the linker's image runs as root, which such a Pod refuses. The files
// that the linker makes are writable by all, so any user does.
func (m *PodMutator) setLinkerUser(ctx context.Context, pod *corev1.Pod) error {
	index := findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName)
	if index < 0 {
		return nil
	}
	runtime, err := runtimeContainerForPod(pod)
	if err != nil {
		return err
	}
	if user, nonRoot := runtimeUser(pod, runtime); user != nil || !nonRoot || m.assignsUserIDs(ctx, pod.Namespace) {
		return nil
	}
	linker := &pod.Spec.InitContainers[index]
	if linker.SecurityContext == nil {
		linker.SecurityContext = &corev1.SecurityContext{}
	}
	linker.SecurityContext.RunAsUser = ptr.To(kernelCacheLinkerUser)
	return nil
}
