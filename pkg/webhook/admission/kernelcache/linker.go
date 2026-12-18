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
	"k8s.io/utils/ptr"

	kernelcacheconfig "github.com/talt5/localmodelcache/pkg/kernelcache/config"
	"github.com/talt5/localmodelcache/pkg/kernelcache/gpumodel"
	"github.com/talt5/localmodelcache/pkg/kernelcache/podconfig"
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

	// kernelCacheLinkerScript finds the GPU model of the node and links the one cache that was
	// made for it. Each cache path is four arguments: the cache's GPU model, its namespace and
	// name, the folder in its image and the folder that the runtime reads. The script reports a
	// gpumodel.Decision, and finds the model as gpumodel.Detect does. It never fails over a cache
	// that does not fit: the Pod starts without it.
	//
	// No word may follow itself, not even "fi" on two lines: dupword, which make precommit runs with
	// --fix, deletes one of them.
	kernelCacheLinkerScript = `set -euf
root="${KERNEL_CACHE_DRIVER_ROOT:-/proc/driver/nvidia}"
words() { echo $1; }
model=""
problem=""
gpus=0
for id in $(ls "$root/gpus" 2>/dev/null); do
    name="Unknown"
    excluded=""
    while IFS= read -r line; do
        case "$line" in
        "Model:"*) name="$(words "${line#*:}")" ;;
        "GPU Excluded:"*) excluded="$(words "${line#*:}")" ;;
        esac
    done <"$root/gpus/$id/information" || name="Unknown"
    [ "$excluded" != "Yes" ] || continue
    gpus=$((gpus + 1))
    case "$name" in
    "" | "Unknown" | *[\"\\]*) problem="the NVIDIA driver does not name the GPU" ;;
    esac
    if [ -n "$model" ] && [ "$model" != "$name" ]; then
        problem="the node has several GPU models, and nothing tells which one the Pod got"
    fi
    model="$name"
done
if [ "$gpus" -eq 0 ] && [ "${KERNEL_CACHE_GPU_REQUESTED:-}" = "true" ]; then
    problem="the Pod requests an NVIDIA GPU, but the linker cannot read its model below $root"
fi
if [ -n "${KERNEL_CACHE_MIG_PROFILE:-}" ]; then
    [ -z "$model" ] || model="$model MIG $KERNEL_CACHE_MIG_PROFILE"
elif [ "$gpus" -gt 0 ]; then
    sliced=0
    for id in $(ls "$root/capabilities" 2>/dev/null); do
        case "$(words "$(ls "$root/capabilities/$id/mig" 2>/dev/null)")" in
        *gi[0-9]*) sliced=$((sliced + 1)) ;;
        esac
    done
    [ "$sliced" -lt "$gpus" ] || problem="the Pod got a MIG slice, and its resources do not name the profile"
fi
[ -z "$problem" ] || model=""
echo "kernel-cache-linker: GPU model: ${model:-none${problem:+, $problem}}"

loaded=""
offered=""
missing=""
while [ "$#" -gt 0 ]; do
    made_for="$1"
    cache="$2"
    source="$3"
    target="$4"
    shift 4
    if [ -n "$problem" ] || [ "$made_for" != "$model" ]; then
        echo "kernel-cache-linker: skipped $cache: made for ${made_for:-no NVIDIA GPU}"
        case ", $offered, " in
        *", ${made_for:-nodes without an NVIDIA GPU}, "*) ;;
        *) offered="$offered${offered:+, }${made_for:-nodes without an NVIDIA GPU}" ;;
        esac
        continue
    fi
    echo "kernel-cache-linker: linking $source to $target"
    if [ ! -d "$source" ]; then
        # The Pod starts without this cache rather than not at all.
        echo "kernel-cache-linker: skipped $target: the cache image has no $source" >&2
        missing="the image of kernel cache $cache has no $source"
        continue
    fi
    mkdir -p "$target"
    # -f: after a node reboot the links of the first run are still there.
    cp -srf "$source"/. "$target"/
    # Runtimes open their lock and log files for writing, which a link into the read-only
    # image volume refuses (EROFS). They create them again on demand.
    find "$target" -type l \( -name '*.lock' -o -name '*.log' \) -exec rm -f {} +
    # Runtimes also rewrite some small files in place, such as vLLM's index of its compiled
    # graphs. They get copies of the small files; the large ones stay linked.
    (cd "$source" && find . -type f ! -name '*.lock' ! -name '*.log' -size ` + kernelCacheLinkerCopyLimit + ` \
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
		Resources:       linkerResources(runtime),
		SecurityContext: podconfig.InjectedSecurityContext(runtime),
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

// linkerResources are the runtime's CPU, memory and ephemeral storage, and no GPU. The requests of
// a Pod are the larger of its init containers' and the sum of its other containers', so an init
// container that asks for what the runtime asks for changes neither them, which the scheduler and
// ResourceQuotas count, nor the Pod's QoS class. It passes any LimitRange that the runtime passes.
func linkerResources(runtime *corev1.Container) corev1.ResourceRequirements {
	resources := corev1.ResourceRequirements{}
	for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory, corev1.ResourceEphemeralStorage} {
		if quantity, found := runtime.Resources.Requests[name]; found {
			if resources.Requests == nil {
				resources.Requests = corev1.ResourceList{}
			}
			resources.Requests[name] = quantity.DeepCopy()
		}
		if quantity, found := runtime.Resources.Limits[name]; found {
			if resources.Limits == nil {
				resources.Limits = corev1.ResourceList{}
			}
			resources.Limits[name] = quantity.DeepCopy()
		}
	}
	return resources
}

// ensureLinker returns the Pod's linker, and adds it before the other init containers when the
// Pod has none.
func ensureLinker(pod *corev1.Pod, runtime *corev1.Container, cfg *kernelcacheconfig.KernelCacheConfig) *corev1.Container {
	if findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName) < 0 {
		pod.Spec.InitContainers = append([]corev1.Container{newLinker(runtime, cfg)}, pod.Spec.InitContainers...)
	}
	return &pod.Spec.InitContainers[findContainerIndex(pod.Spec.InitContainers, kernelCacheLinkerName)]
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
	if user, nonRoot := podconfig.RuntimeUser(pod, runtime); user != nil || !nonRoot || m.assignsUserIDs(ctx, pod.Namespace) {
		return nil
	}
	linker := &pod.Spec.InitContainers[index]
	if linker.SecurityContext == nil {
		linker.SecurityContext = &corev1.SecurityContext{}
	}
	linker.SecurityContext.RunAsUser = ptr.To(kernelCacheLinkerUser)
	return nil
}
