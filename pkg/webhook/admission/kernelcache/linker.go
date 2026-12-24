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
	linkerCPUInfoEnv        = "KERNEL_CACHE_CPUINFO"
	linkerTerminationLogEnv = "KERNEL_CACHE_TERMINATION_LOG"

	// kernelCacheLinkerScript finds the GPU model of the node, or on a node without an NVIDIA GPU
	// its CPU model, and links the one cache that was made for it. Each cache path is five
	// arguments: the cache's GPU model and CPU model, its namespace and name, the folder in its
	// image and the folder that the runtime reads. The script reports a gpumodel.Decision, and
	// finds the models as gpumodel.Detect and cpumodel.Detect do. It forks no process for each line
	// of cpuinfo, which has thousands on a large node.
	//
	// It never fails, since the Pod would not start: a cache that does not fit is left out, one that
	// cannot be linked, such as on a full disk, is taken away again, since the runtime may trust an
	// index that names files which are missing, and the trap on EXIT turns every other error into a
	// decision that says so.
	//
	// No word may follow itself, not even "fi" on two lines: dupword, which make precommit runs with
	// --fix, deletes one of them.
	kernelCacheLinkerScript = `set -euf
model=""
cpu=""
loaded=""
finished=""
report() {
    decision="{\"gpuModel\":\"$model\",\"cpuModel\":\"$cpu\",\"identified\":$1,\"kernelCache\":\"$loaded\",\"message\":\"$2\"}"
    echo "kernel-cache-linker: $decision"
    for file in "${KERNEL_CACHE_DECISION_FILE:-}" "${KERNEL_CACHE_TERMINATION_LOG:-/dev/termination-log}"; do
        [ -z "$file" ] || echo "$decision" >"$file" || true
    done
}
empty() { find "$1" -mindepth 1 -delete 2>/dev/null || true; }
stop() {
    [ -z "$finished" ] || exit 0
    set +e
    [ -z "$loaded" ] || empty "$target"
    model=""
    cpu=""
    loaded=""
    report false "the linker failed; its log says why"
    exit 0
}
trap stop EXIT
root="${KERNEL_CACHE_DRIVER_ROOT:-/proc/driver/nvidia}"
cpuinfo="${KERNEL_CACHE_CPUINFO:-/proc/cpuinfo}"
words() { echo $1; }
squeeze() {
    set -- $1
    squeezed="$*"
}
# link gives the runtime the files of one cache folder.
link() {
    mkdir -p "$target" &&
        # -f: after a node reboot the links of the first run are still there.
        cp -srf "$source"/. "$target"/ &&
        # Runtimes open their lock and log files for writing, which a link into the read-only
        # image volume refuses (EROFS). They create them again on demand.
        find "$target" -type l \( -name '*.lock' -o -name '*.log' \) -exec rm -f {} + &&
        # Runtimes also rewrite some small files in place, and databases of any size, such as
        # cuTile's, and the index of the graphs that vLLM or SGLang compiled. They get copies of
        # those, and of what is next to a build.ninja: FlashInfer runs ninja there at each start,
        # with the paths that its links lead to, so ninja would write into the image volume. The
        # copies keep their dates, by which ninja knows that there is nothing to build. The other
        # large files stay linked.
        (cd "$source" && find . -type f ! -name '*.lock' ! -name '*.log' \
            \( -size ` + kernelCacheLinkerCopyLimit + ` -o -name '*.db*' -o -name '*_compile_cache.py' \
            -o -execdir test -e build.ninja ';' \) \
            -exec cp --remove-destination --preserve=timestamps --parents -t "$target" {} +)
}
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
if [ "$gpus" -eq 0 ] && [ -z "$problem" ]; then
    # The model name of each processor, or on arm64, whose kernel names none, its implementer
    # and part. Compiled CPU kernels use the instructions of the CPU that compiled them.
    name=""
    names=0
    part=""
    parts=0
    implementer=""
    while IFS= read -r line; do
        case "$line" in
        "model name"*:*)
            squeeze "${line#*:}"
            [ "$names" -gt 0 ] && [ "$squeezed" = "$name" ] || names=$((names + 1))
            name="$squeezed"
            ;;
        "CPU implementer"*:*)
            squeeze "${line#*:}"
            implementer="$squeezed"
            ;;
        "CPU part"*:*)
            squeeze "${line#*:}"
            squeezed="implementer $implementer part $squeezed"
            [ "$parts" -gt 0 ] && [ "$squeezed" = "$part" ] || parts=$((parts + 1))
            part="$squeezed"
            ;;
        esac
    done <"$cpuinfo" || names=0
    if [ "$names" -gt 0 ]; then
        cpu="$name"
        count="$names"
    else
        cpu="$part"
        count="$parts"
    fi
    case "$count:$cpu" in
    0:*) problem="the linker cannot read the CPU model in $cpuinfo" ;;
    1: | 1:*[\"\\]*) problem="the kernel does not name the CPU" ;;
    1:*) ;;
    *) problem="the node has several CPU models, and nothing tells which one the Pod runs on" ;;
    esac
fi
[ -z "$problem" ] || model=""
[ -z "$problem" ] || cpu=""
echo "kernel-cache-linker: GPU model: ${model:-none}"
[ "$gpus" -gt 0 ] || echo "kernel-cache-linker: CPU model: ${cpu:-unknown}"
[ -z "$problem" ] || echo "kernel-cache-linker: $problem"
here="${model:-the CPU $cpu}"

offered=""
missing=""
while [ "$#" -gt 0 ]; do
    made_for="$1"
    made_for_cpu="$2"
    cache="$3"
    source="$4"
    target="$5"
    shift 5
    if [ -n "$problem" ] || [ "$made_for" != "$model" ] || { [ -z "$model" ] && [ "$made_for_cpu" != "$cpu" ]; }; then
        if [ -n "$made_for" ]; then
            label="$made_for"
        elif [ -n "$made_for_cpu" ]; then
            label="the CPU $made_for_cpu"
        else
            label="a CPU that they do not name"
        fi
        echo "kernel-cache-linker: skipped $cache: made for $label"
        case ", $offered, " in
        *", $label, "*) ;;
        *) offered="$offered${offered:+, }$label" ;;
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
    if ! link; then
        empty "$target"
        missing="the linker could not link kernel cache $cache, such as on a full disk; its log says why"
        continue
    fi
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
    message="no kernel cache for $here; the mounted caches are for $offered"
fi
identified=true
[ -z "$problem" ] || identified=false
report "$identified" "$message"
finished=true`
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
