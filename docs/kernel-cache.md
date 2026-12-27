# Kernel cache

The kernel cache captures the compiled kernels (for example vLLM's `torch.compile`, Triton and
TileLang caches) of a running Deployment, or of a [LeaderWorkerSet](#multi-node-serving-with-leaderworkerset)
that runs a model on several nodes, and mounts them into its later Pods, so they skip compilation.

## Turn it on

The `kernelcache` key of `localmodelcache-config` turns the feature on and sets the registry
captured images are pushed to. The cluster must support OCI image volumes, which
Kubernetes 1.35 and OpenShift 4.22 enable by default. With Helm and the
registry of OpenShift:

```yaml
localmodelcache:
  kernelcache:
    enabled: true
    registry:
      endpoint: image-registry.openshift-image-registry.svc:5000
      caConfigMapRef: {name: openshift-service-ca.crt, key: service-ca.crt}
      auth:
        type: serviceAccountToken
        # The chart lets the controller bind these roles in the namespaces of the workloads.
        pushRoleRef: {kind: ClusterRole, name: "system:image-builder"}
        pullRoleRef: {kind: ClusterRole, name: "system:image-puller"}
```

On OpenShift, every namespace has the ConfigMap `openshift-service-ca.crt`. For another registry with
a CA of its own, create the ConfigMap that `caConfigMapRef` names in:

- each namespace whose workloads use the kernel cache, since the capture container mounts it.
  Without it, the capture fails with `CaptureFailed`;
- the controller's namespace. The controller uses it when a namespace has none, for example to delete
  the cache images of a namespace that is being deleted.

The container runtime of the nodes must trust the CA as well.

Then name the nodes that get the images in a `KernelCacheNodeGroup`. Its `nodeSelector` and
`tolerations` also place the kernel cache agent:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: KernelCacheNodeGroup
metadata:
  name: gpu
spec:
  nodeSelector:
    local.cache.ai/node: worker
```

If the agent, the DaemonSet `localmodelcache-kernelcache-agent`, does not run on a node of the group, look
for an `InvalidNodeSelector` or `InvalidTolerations` event in `kubectl describe kernelcachenodegroup <group>`.

### Pull access of the workloads

A Pod pulls its caches, and `kernelcache.prefetchImage`, with its own credentials. The kubelet asks for
them even when the node has the image already, since Kubernetes 1.35. Without access, the Pod waits in
`Init:ErrImagePull` with `authentication required`.

- **The registry of OpenShift:** every ServiceAccount has a pull secret for it. Kubernetes gives a Pod
  the secrets of its ServiceAccount only when the Pod lists none, so a Deployment with
  `imagePullSecrets` of its own loses that login. Link its secrets to the ServiceAccount, and remove
  `imagePullSecrets` from the Pod template:

  ```sh
  oc secrets link <service account> <pull secret> --for=pull -n <namespace>
  ```

  The webhook warns about such a Pod with a `KernelCacheWarning` event.
- **Another registry that asks for a login:** add a pull secret for it to the ServiceAccount. The kernel
  cache can push with the same one: see [A registry with a login](#a-registry-with-a-login).

### A registry with a login

For a registry that asks for a user name and a password or token, such as Artifactory, Harbor or Quay, set
`auth.type: pullSecret`. The kernel cache then logs in with ordinary pull secrets, of the type
`kubernetes.io/dockerconfigjson`:

```yaml
localmodelcache:
  kernelcache:
    enabled: true
    registry:
      endpoint: docker-local.artifactory.example
      auth:
        type: pullSecret
        pullSecretName: kernel-cache-registry
```

The endpoint is the address that you would give `docker push`, without the image. It can have a path, as when
Artifactory serves its repositories under one host: `artifactory.example/docker-local`. The images go to
`<endpoint>/<namespace>/kernel-cache-<workload>`. The registry must use TLS, also for a test.

Create the pull secret in three places:

1. **The namespace of each workload.** The capture pushes with it, and the nodes pull with it. Create it, and
   link it to the ServiceAccount of the workload:

   ```sh
   kubectl create secret docker-registry kernel-cache-registry -n <namespace> \
     --docker-server=docker-local.artifactory.example --docker-username=<user> --docker-password=<token>
   # OpenShift:
   oc secrets link default kernel-cache-registry --for=pull -n <namespace>
   # Kubernetes. This replaces the list, so name the pull secrets that the ServiceAccount has already as well:
   kubectl patch serviceaccount default -n <namespace> -p '{"imagePullSecrets": [{"name": "kernel-cache-registry"}]}'
   ```

   Pods that start after that have it. A Pod template that lists `imagePullSecrets` gets none of its
   ServiceAccount, so add the pull secret to that list instead.
2. **The namespace of the controller**, `localmodelcache`, under the name in `pullSecretName`. The controller signs,
   checks and deletes images with it, also when the namespace of the workload is gone.
3. **The namespace of the prefetch Jobs**, `localmodelcache-kernelcache-jobs`, under the same name. The nodes get new
   caches before a Pod needs them with it.

The three can have different users. These are the rights that each needs, by their names in Artifactory:

| Pull secret in | Rights |
| --- | --- |
| The workload's namespace | Read and Deploy/Cache. Delete/Overwrite as well, if the revision of a workload is to capture again while its old image is still in the registry: the new image gets the same tag. |
| The controller's namespace | Read, Deploy/Cache and Delete/Overwrite. With `imagePolicy: retain`, it needs Delete/Overwrite only to sign the same image again. |
| The namespace of the prefetch Jobs | Read. |

**Who can use the login of a workload:** everybody who may read the Secrets of its namespace, or create Pods
there. Give it a user that may push only under `<namespace>/` in the repository, and never the login of the
controller, which can delete. For a capture, the controller copies the login to this one registry, and nothing
else of the pull secret, to a Secret `mcv-registry-<id>`. Only the capture container mounts it, not the runtime,
and the controller deletes it once the capture ends.

**When a Pod has several pull secrets**, the capture pushes with the one named `pullSecretName`, and otherwise with
the first that has a login for the registry. So when the workloads already have a pull secret that may only
read, give the one that may push that name.

**Without a login**, or with a wrong one, Pods still start:

- A Pod without one does not capture. A `KernelCacheSkipped` event on its Deployment says what is missing.
- A capture whose login is wrong or may not push fails after three tries, with a `KernelCacheCaptureFailed`
  event that quotes the registry.
- When the controller's login is missing or wrong, it cannot sign the captures, so no Pod loads them. The
  `Ready` condition of the `KernelCacheCapture` says why, and the controller tries again every minute.
- A Pod that gets a cache and has no login to pull it gets a `KernelCacheWarning` event. If the registry refuses the
  node, the controller [replaces the Pod](#a-pod-that-the-kernel-cache-keeps-from-starting) after a minute by one
  without the cache.

## Opt in a Deployment

A Deployment opts in with annotations on its Pod template:

| Annotation | Value |
| --- | --- |
| `local.cache.ai/kernelcache-supported` | `"true"` to opt in, in any case. |
| `local.cache.ai/kernelcache-model-uri` | The model the Pod serves. It is part of the cache identity, and a Pod without it starts without the kernel cache. |
| `local.cache.ai/kernelcache-container` | The runtime container. Needed only when the Pod has more than one. |
| `local.cache.ai/kernelcache-nodegroup` | The `KernelCacheNodeGroup` of the cache. Needed only when the node is in more than one. |
| `local.cache.ai/kernelcache-sidecar-injection` | `"true"` or `"false"` to override capture for this workload. |

A full example is [docs/samples/vllm-kernel-cache.yaml](samples/vllm-kernel-cache.yaml). A
LeaderWorkerSet opts in the same way, on both of its templates: see
[Multi-node serving](#multi-node-serving-with-leaderworkerset).

> **Capture needs a readiness probe.** The runtime container must have a `readinessProbe` or a
> `startupProbe`, such as vLLM's `/health` on port 8000, of any kind. The capture starts once the
> runtime is ready, after it has compiled its kernels, so use a probe that passes only then: one that
> passes earlier, such as `exec: true`, captures an empty folder. Without a probe, the Pod starts without
> capture, with the admission warning
> `kernel cache capture skipped: container "vllm" needs a readinessProbe: ...`.

The API server returns the webhook's warnings to whoever creates the Pod: the ReplicaSet of a
Deployment, or LWS. So the webhook also records them as Warning events on the Deployment or the
LeaderWorkerSet: `KernelCacheSkipped` when the Pod starts without its cache or does not capture, and
`KernelCacheWarning` for the others. See them in `kubectl describe deployment <name>`, or list them
with `kubectl get events --field-selector reason=KernelCacheSkipped`.

The cache is the runtime container's `VLLM_CACHE_ROOT`. When it sets none, the webhook sets it: to
`.cache/vllm` in the [`HOME` that the container sets](#a-cache-in-home), or else to `/var/cache/vllm`.
The `HOME` that the image or the platform gives does not count: OpenShift runs images with `HOME=/`,
and they often cannot enter `/root`. A Pod whose own `VLLM_CACHE_ROOT` differs from the one its cache
was captured with gets the cache at its own.

A cache fits a Pod with the same image, model, options, environment and user, because vLLM keys
its compiled kernels by all of them. It loads only on the [GPU model](#gpu-models) it was made on, or
when it was made without an NVIDIA GPU, on the [CPU model](#cpu-models). When the cache that a
revision captured no longer fits its Pods, for example after an upgrade that counts more of these,
or its `KernelCache` was deleted, the next Pod of the revision that loads no cache captures again.

- Options that only change how the runtime serves, such as `--port`, `--api-key`,
  `--served-model-name` or `--gpu-memory-utilization`, do not count. Neither do options set to
  the runtime's default, such as `--tensor-parallel-size 1`.
- Every `VLLM_*`, `TORCH_*`, `TORCHINDUCTOR_*`, `TRITON_*`, `CUDA_*`, `FLASHINFER_*`, `TILELANG_*`,
  `CUTE_DSL_*`, `FLASH_ATTENTION_*`, `HUMMING_*`, `TRTLLM_*`, `B12X_*`, `QUACK_*`, `MINFER_*`,
  `MM_SPARSE_ATTN_*` and `SGLANG_*` variable counts, and so do `FA_LOG_LEVEL`, `USER`, `LOGNAME`, `HOME`,
  the variables of the [caches that you add](#add-a-cache) and the user that the Pod sets.
- So do the variables of Hugging Face's offline mode and cache, `HF_HUB_OFFLINE`,
  `TRANSFORMERS_OFFLINE`, `HF_HOME`, `HF_HUB_CACHE`, `HUGGINGFACE_HUB_CACHE` and `XDG_CACHE_HOME`,
  when the runtime serves a model ID such as `Qwen/Qwen3-4B`. In offline mode vLLM replaces the ID
  with the path of the model's snapshot in the Hugging Face cache, and keys its compiled models by
  that path. They do not count for a model that the arguments name by a path that starts with `/`,
  `./` or `../`, or in `s3://`, `gs://` or `az://`: vLLM keys it by that path either way.
- Offline, vLLM uses the snapshot that the Hugging Face cache names as current. Once a newer snapshot
  of the model is downloaded, the Pods compile again, and the check reports their cache
  [`Ignored`](#caches-that-the-runtime-ignores).
  Pin the model with `--revision <commit>`, or delete the `KernelCache` after the download so that
  the next Pod captures again. The webhook warns about a model ID served offline without a commit.
- The daily release check asks each new vLLM release whether it hashes any of the options that do not
  count, and fails if it does (`hack/release-check/check-vllm-hash.py`).
- The image must name a version tag or a digest. A Pod with a `latest` or untagged image is not
  captured, because no Pod could tell which image its cache was made with.

## A cache in HOME

When the runtime container sets `HOME` under `env`, the cache path is `.cache/vllm` in it, which is
vLLM's own default. Only the cache path moves: everything else in `HOME` stays as it is. The cache
follows `HOME` where the runtime can still write to the rest of `.cache`:

| The runtime container | Cache path |
| --- | --- |
| runs as root with `runAsUser: 0` | `$HOME/.cache/vllm` |
| has an `emptyDir` at `$HOME/.cache`, or at `$HOME` or a parent of it | `$HOME/.cache/vllm` |
| has another volume inside `$HOME/.cache`, such as a claim at `$HOME/.cache/huggingface` | `$HOME/.cache/vllm` |
| has none of these | `/var/cache/vllm` |

The reason is that Kubernetes mounts the cache there, and the container runtime makes the folders that a
mount lacks as root. Where the image has no `$HOME/.cache`, a user other than root could then write
nothing else to it, and vLLM could not download a model. The webhook cannot see which user the image or
OpenShift gives the container. So on OpenShift, or for an image with a user of its own, add an
`emptyDir`:

```yaml
containers:
  - name: vllm
    env:
      - {name: HOME, value: /home/app}
    volumeMounts:
      - {name: home-cache, mountPath: /home/app/.cache}
volumes:
  - name: home-cache
    emptyDir: {}
```

It hides the files that the image has in that folder, such as a model.

The cache path also stays `/var/cache/vllm` when:

- a variable, the command or a volume of the container uses `/var/cache/vllm` or a folder in it, such
  as `CUDA_CACHE_PATH: /var/cache/vllm/nv`;
- `HOME` comes from `valueFrom` or another variable, or the container also sets `XDG_CACHE_HOME`, which
  vLLM prefers to `HOME`;
- the volume at `$HOME` or `$HOME/.cache` is not an `emptyDir`, since the folder that the mount needs
  would stay in it;
- an init container also mounts the `emptyDir` at `$HOME`, since it may not expect a `.cache` there.

The cache works the same at both paths. A `KernelCacheWarning` event says why it stays where you may look
for the kernels in `HOME`: when the container has a volume at `$HOME`, at `$HOME/.cache` or in
`$HOME/.cache/vllm`, and when the webhook cannot read `HOME`.

The webhook does not see a `HOME` that the container sets only through `envFrom`. A cache stays at the
path that it was captured with, and moves when it is captured again. A Pod that cannot have it there
gets it at `/var/cache/vllm`. To keep the cache path there with any `HOME`, set
`VLLM_CACHE_ROOT: /var/cache/vllm`.

## Settings of the runtime

The capture takes what is in the cache path. Runtimes and their kernel libraries also keep compiled
kernels elsewhere, under `HOME` or `/tmp`, so the webhook points each of these caches into a folder of
the cache path, unless the runtime container sets the variable itself:

| Variable | Folder | What it holds |
| --- | --- | --- |
| `VLLM_CACHE_ROOT` | the cache path | vLLM's compiled models. vLLM 0.35 also keeps DeepGEMM's kernels there (`deep_gemm`). |
| `CUDA_CACHE_PATH` | `nv` | The CUDA driver's JIT cache. Without it, the driver compiles its kernels again at every start: in a test of vLLM 0.35.0 with Qwen3-0.6B, a start from the kernel cache took 109 seconds without it and 53 with it. |
| `TRITON_CACHE_DIR` | `triton` | Triton's kernels and launchers. Without it, vLLM 0.35 does not find those of its sampler in the cache, and compiles them again at every start. The webhook does not set it when the container sets `TRITON_HOME`, which places them as well. |
| `TORCHINDUCTOR_CACHE_DIR` | `inductor` | Inductor's cache, for runtimes that do not set their own, such as SGLang before 1.0 with `--enable-torch-compile`. vLLM on GPUs sets its own in its compiled models. |
| `FLASHINFER_WORKSPACE_BASE` | `flashinfer` | FlashInfer's autotuning, which vLLM 0.35 runs at every start, and its JIT modules and the cubins that it downloads, for images without `flashinfer-jit-cache` and `flashinfer-cubin`. |
| `TILELANG_CACHE_DIR` | `tilelang` | TileLang's kernels, such as those of vLLM 0.34 for DeepSeek V4 and later. |
| `CUTE_DSL_CACHE_DIR` | `cutedsl` | The CuTeDSL kernels of functions with `@cute.jit`. See [Kernels that no cache can hold](#kernels-that-no-cache-can-hold) for the others. |
| `CUDA_TILE_CACHE_DIR` | `cutile` | cuTile's kernels, which FlashInfer 0.7 uses. |
| `FLASH_ATTENTION_CUTE_DSL_CACHE_DIR` | `flashattention` | FlashAttention 4's kernels, which vLLM uses on data-center Blackwell GPUs, such as the B200, and for some models on Hopper GPUs, but not on RTX PRO GPUs. FlashAttention writes them to disk only when `FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED` is `1`, so the webhook sets that too, unless the container sets either variable itself. |
| `HUMMING_CACHE_DIR` | `humming` | Humming's kernels, which vLLM 0.32 and later prefer for quantized models on Hopper GPUs, such as the H100. |
| `TRTLLM_DG_CACHE_DIR` | `trtllm_dg` | The DeepGEMM kernels that FlashInfer 0.7 compiles with `nvcc` for FP8 models on Hopper GPUs, such as the H100 and H200. vLLM 0.35 uses them for models in block-scaled FP8, as those of Qwen and DeepSeek are. |
| `B12X_COMPILE_CACHE_DIR` | `b12x` | The kernels of b12x, a part of FlashInfer that vLLM 0.35 uses on RTX PRO GPUs. |
| `QUACK_CACHE_DIR` | `quack` | The kernels of QuACK's own functions. SGLang 1.0 can multiply matrices with them on RTX PRO GPUs, for language models only when `SGLANG_USE_QUACK_SWIGLU_GEMM` is `1`. |
| `MINFER_FMHA_CACHE_DIR` | `minfer_fmha` | The attention kernels that vLLM 0.35 compiles with `nvcc` for MiniMax M3. |
| `MM_SPARSE_ATTN_AOT_CACHE` | `minfer_mm_sparse_attn` | The CuTeDSL kernels of MiniMax M3's sparse attention in vLLM 0.35. |
| `SGLANG_JIT_CACHE_DIR` | `sglang_jit` | SGLang 1.0's own kernels, which it compiles when it first needs them. The webhook does not set it when the container sets `SGLANG_CRASH_ON_JIT_COMPILE` to anything but a false value (`false`, `0`, `no`, `n` or `off`), since the image then has these kernels in the default folder. |
| `SGLANG_CACHE_DIR` | `sglang` | SGLang 1.0's caches: DeepGEMM, CuTe and its other compiled kernels. The capture leaves out the data that SGLang keeps there too: folders named `paged_experts`, `model_streamer` or `ple`, wherever they are in the cache path. The webhook does not set it when the container sets `SGLANG_USE_SGL_FA3_KERNEL` to anything but a true value (`true`, `1`, `yes`, `y` or `on`), since SGLang then needs the `kernels.lock` that its image keeps in its own cache folder. The cache of such a Pod lacks what SGLang compiles into that folder. |

The capture takes any compiled kernels in the cache path, whatever library made them. For a library
that is not in this table, see [Add a cache](#add-a-cache).

In a test of vLLM 0.35.0 with Qwen3-14B FP8 on an RTX PRO 4500, a start from a cache with these
folders was ready in 89 seconds, against 138 from a cache of `VLLM_CACHE_ROOT` alone: FlashInfer's
autotuning took 0.5 seconds instead of 14, and capturing CUDA graphs 7 instead of 28.

vLLM runs some models without `torch.compile`, such as DeepSeek V4.1. All of their kernels are in the
folders of Triton, TileLang and other libraries. In a test without a GPU, compiling the TileLang
kernels that vLLM 0.34.0 warms up for DeepSeek V4.1 Flash took 32 seconds on 4 CPUs, and loading them
from a captured cache 0.5. In the same way, one of SGLang 1.0.1's own kernels took 13 seconds to
compile and 0.6 to load, and one that vLLM 0.35.0 compiles for MiniMax M3 took 27 seconds and less than
0.1.

In another test without a GPU, on 4 CPUs, compiling three attention kernels of FlashAttention 4 took 13
seconds with vLLM 0.34.0, and compiling the 56 kernels that Humming picks for two FP8 layers on an H100
took 57. Loading them from a kept cache took less than 1 second each.

SGLang gains less. In tests of SGLang 1.0.0 on an RTX PRO 4500, the cache held 103 MB with Qwen3-4B
and 97 MB with Qwen3-14B FP8, nearly all of it the CUDA driver's cache, and a start from it was no
faster. For Qwen3-4B, capturing CUDA graphs took 38 to 48 seconds with it and 38 without it; for
Qwen3-14B FP8, 128 seconds with it and 118 to 120 without it. To keep the CUDA driver's cache out of
the images of such a runtime, set `CUDA_CACHE_PATH` to a folder outside the cache path, such as
`/tmp/nv`.

With the default cache path, the CUDA driver's cache is `/var/cache/vllm/nv`. A variable that the
container sets, to any value, is kept, and that cache is captured only when it points into the cache path.
A variable that the container sets only through `envFrom` is not seen: the webhook's value wins, as
`env` does over `envFrom`, so set it under `env` to keep it. The webhook warns when it sets variables
in a container with `envFrom`, and names them. It sets none of these for a cache path that you
configure for Triton (`io.triton.cache`).

The webhook leaves some variables alone on purpose:

- `FLASHINFER_CUBIN_DIR` would replace the cubins that the image installs with `flashinfer-cubin`,
  as the vLLM images do, and FlashInfer would download them, which fails in an air-gapped cluster.
- `XDG_CACHE_HOME` would bring the models that Hugging Face downloads into the cache.

vLLM images before 0.11.1 download FlashInfer's cubins into `~/.cache/flashinfer` when they are built.
`FLASHINFER_WORKSPACE_BASE` hides them, and FlashInfer then downloads them again, which fails in an
air-gapped cluster. Set `FLASHINFER_WORKSPACE_BASE: /root` in the runtime container of these images.
Later images install the cubins with `flashinfer-cubin`, which the variable does not move.

The caches that the webhook moves, and their folders, are part of the cache's identity: a cache
captured before it moved one lacks it, and does not fit. So are the variables that you set, so the next
Pod captures once more after you set one.

On OpenShift, vLLM on CPUs does not start without a `TRITON_CACHE_DIR` that it can write to, because
`HOME` is `/`. The webhook sets it in the Pods that use the kernel cache. Set it yourself in others.

Humming keeps its locks under `HOME`, with or without the kernel cache. Where `HOME` cannot be written,
as on OpenShift when nothing sets it, vLLM fails with `Permission denied: '/.humming'` once it uses a
kernel of Humming. Set `HUMMING_TMP_DIR` to a folder that it can write to, such as `/tmp/humming`.

### Add a cache

Each release of LocalModelCache adds the kernel caches that new versions of vLLM and SGLang brought in to
the table above. You can add one yourself, without a new release, in the values of the chart:

```yaml
localmodelcache:
  kernelcache:
    runtimeCaches:
      newlib:                             # its folder of the cache path
        folderEnv: NEWLIB_CACHE_DIR       # the variable with which the library places its cache
        env:                              # optional: other variables to set with it
          NEWLIB_CACHE_ENABLED: "1"
```

The webhook then sets `NEWLIB_CACHE_DIR` to the folder `newlib` of the cache path, such as
`/var/cache/vllm/newlib`, and `NEWLIB_CACHE_ENABLED` to `1`, in every runtime container that uses the
kernel cache. A container that sets `NEWLIB_CACHE_DIR` itself gets neither, and one that sets only
`NEWLIB_CACHE_ENABLED` keeps its value. The setting applies to the next Pods that start; the controller
needs no restart.

- **Each workload captures once more** after you add, change or remove an entry, since the caches from
  before lack the folder.
- **An entry wins over a built-in cache** with its folder or one of its variables. When a later release
  brings the same cache, nothing changes for you until you remove the entry.
- **To turn a built-in cache off**, name its folder: `sglang_jit: {enabled: false}`.
- **The values under `env` are set as they are.** Do not name the cache path in them, since it can differ
  between workloads. A library that keeps two folders needs an entry for each.
- **To try one in a single workload**, set the variable in its runtime container instead, such as
  `NEWLIB_CACHE_DIR: /var/cache/vllm/newlib`.

Helm refuses an entry that cannot work, such as one that sets `HOME`, takes a folder that vLLM uses, or
misspells the name of a built-in cache. When such an entry reaches the ConfigMap `localmodelcache-config`
another way, it has no effect, and a `KernelCacheWarning` event on each workload says what is wrong with
it. The other caches keep working.

A library's documentation names its variable, or its source where it calls `getenv`. The files of a cache
keep their dates, but some libraries still compile again when they find their kernels in a copied folder.
After the next start, the `KernelCacheUsed` or `KernelCacheIgnored` event of the Pod shows
[whether it used them](troubleshooting.md#did-this-start-use-the-cache).

The runtime gets copies of the files up to 1 MiB, of databases (`*.db*`) and of the folders in which a
library builds with ninja, and links to the other files, in a volume that it can only read. A library that
writes to a linked file, instead of replacing it, fails with `Read-only file system`.

### Kernels that no cache can hold

Some kernels are compiled again at every start, because the library never writes them to disk:

- vLLM's own CuTeDSL kernels that use `cute.compile`, unlike those of FlashAttention 4. In vLLM 0.34
  these are kernels of DeepSeek V4 and later on data-center Blackwell GPUs (`FusedWoAKernel` and
  `SwapABDecodeKernel`), and count in `JIT kernel warmup finished in`. In the test above, they took 22
  seconds with CuTeDSL 4.8.0. On Hopper GPUs, vLLM uses neither.
- Kernels that a runtime keeps outside the cache path, with a path that no variable moves.

The webhook does not change `HOME` or `XDG_CACHE_HOME` to catch every library at once. That would hide the
models and tokens that the runtime looks for under `~/.cache/huggingface`, and bring downloads into the
cache.

## GPU models

Compiled kernels only suit the GPU model they were compiled on. So each cache records its model, and a
Pod loads a cache only on a GPU of the same model. There is nothing to set:

```console
$ kubectl get kernelcaches
NAME                                                     STATE   REASON       READY-NODES   NODES   GPU         CPU   MOUNTTYPE   PODS-USING   AGE
qwen-kcc-85469f6665-l4-74f6e0a16d7e2caa1773dc66          Ready   CacheReady   1             1       NVIDIA L4         oci         1            5m
qwen-kcc-85469f6665-tesla-t4-3ca757b7f0031627f663e8e3    Ready   CacheReady   1             1       Tesla T4          oci         2            3d
```

The scheduler picks the node after the webhook ran, so the webhook mounts the matching cache of each
GPU model that the Pod can land on. On the node, the init container `kernel-cache-linker` reads the
GPU's name from the NVIDIA driver and links the cache of that model. The kernel cache never changes
where a Pod runs: it adds no node selector and requests no GPU.

A Pod on a GPU model that has no cache yet starts without one and captures it. Its event says why:

```
KernelCacheNotLoaded: no kernel cache for NVIDIA L4; the mounted caches are for Tesla T4
```

A Deployment can therefore move between GPU models. The first Pod on a new model captures, the next
ones load its cache, and the caches of the other models stay for when the Deployment returns.

| Case | What happens |
| --- | --- |
| Nodes without an NVIDIA driver | Their caches have no `gpuModel` and load only on such nodes with the same [CPU model](#cpu-models). The GPUs of other vendors are not told apart. |
| A node with several GPU models | No cache loads and none is captured, because nothing tells which GPU the Pod got. |
| A MIG slice, requested as `nvidia.com/mig-<profile>` | The profile is part of the model, such as `NVIDIA A100-SXM4-80GB MIG 1g.10gb`. |
| A MIG slice, requested as `nvidia.com/gpu` | No cache loads and none is captured, because the request does not name the profile. |
| A `KernelCache` that you create | Set `spec.artifact.gpuModel` to the name that `nvidia-smi --query-gpu=name --format=csv,noheader` prints. Without it, the cache does not load on NVIDIA GPUs. |

In a cluster with several GPU models, a Pod pulls the cache image of each model it can land on. A Pod
whose `nodeSelector`, required node affinity or MIG request leaves one model gets that model's cache
only.

## CPU models

On a node without an NVIDIA GPU, the kernels that a runtime compiles use the instructions of the
node's CPU: torch builds them with `-march=native`, and they crash with an illegal instruction on a
CPU that lacks one. So a cache made there records the CPU model, the `model name` in `/proc/cpuinfo`
(on arm64, which names none, the CPU's implementer and part), and loads only on nodes with the same
model. It works as for GPU models: the webhook mounts the cache of each CPU model that the Pod can land
on, the linker links the one of the node's CPU, and a Pod on a CPU model without a cache captures
one:

```
KernelCacheNotLoaded: no kernel cache for the CPU AMD EPYC 7R32; the mounted caches are for the CPU Intel(R) Xeon(R) Platinum 8488C
```

```console
$ kubectl get kernelcaches
NAME                                                             STATE   REASON       READY-NODES   NODES   GPU   CPU                               MOUNTTYPE   PODS-USING   AGE
qwen-kcc-56fbc478cb-amd-epyc-7r32-6397a6c693b1e7bea71828f4       Ready   CacheReady   1             1             AMD EPYC 7R32                     oci                      3m
qwen-kcc-56fbc478cb-intel-r-xeon-r-pl-4b69b7fe2952d1f15dc2b7b6   Ready   CacheReady   1             1             Intel(R) Xeon(R) Platinum 8488C   oci         1            10m
```

`kubectl get kernelcachenodes -o wide` shows the CPU models of each node. A cache made on a GPU node
does not depend on the CPU next to the GPU.

| Case | What happens |
| --- | --- |
| A node with several CPU models, such as an ARM board with big and little cores | No cache loads and none is captured, because nothing tells which CPU the Pod runs on. |
| A CPU that `/proc/cpuinfo` names in another way, as on IBM Z or Power | No cache loads and none is captured. |
| A runtime that uses only the CPU, on a node with an NVIDIA GPU | Its cache is made for the GPU model, since Pods that share a GPU through KAI Scheduler request none either. Its CPU kernels could then load on another CPU next to that GPU, so keep such runtimes on nodes without a GPU. |
| A cache captured before 0.7 | It names no CPU model and loads on no node. The next Pod captures a new one. |
| A `KernelCache` that you create for nodes without an NVIDIA GPU | Set `spec.artifact.cpuModel` to the CPU model that the `KernelCacheNode` of such a node lists in `status.cpuModels`. Without it, the cache loads on no node. |

## Capture

The first Pod of a revision on a GPU model without a cache captures it. Once its runtime container is
ready, the controller adds the
[ephemeral container](https://kubernetes.io/docs/concepts/workloads/pods/ephemeral-containers/)
`kernel-cache-capture-<session>` to the Pod. It reads the runtime's cache path, packs the files that
changed after the Pod's init containers ended into an image, pushes it, and exits. The controller
then signs the image and creates the `KernelCache`. The Pod keeps serving throughout, and its
readiness never depends on the capture.

```console
$ kubectl get kernelcachecaptures
NAME                                           PHASE      GPU                                            IMAGE
qwen-kcc-77885694c9-rtx-pro-4500-blac-856688   Complete   NVIDIA RTX PRO 4500 Blackwell Server Edition   registry.example/perf/kernel-cache-qwen@sha256:b237…
$ kubectl get pod qwen-77885694c9-nws4r -o jsonpath='{.status.ephemeralContainerStatuses[0].state.terminated.message}'
{"state":"Succeeded","imageReference":"registry.example/perf/kernel-cache-qwen@sha256:b237…","cacheSizeBytes":32734248,"completedAt":"2026-12-18T03:57:09.252057549Z","kernels":"tilelang 10, triton 28"}
```

`kernels` counts the compiled files in each folder of the cache. vLLM's compiled models
(`torch_compile_cache`) are of another format and may not count. An event on the Pod says the same
(`KernelCacheCaptured`), or why the capture failed (`KernelCacheCaptureFailed`).

The capture leaves out what is not kernels: Hugging Face's downloads, SGLang's data folders, model
weights (`*.safetensors` and `*.gguf` files), symbolic links and special files. The image holds at
most `kernelcache.captureSizeLimit` of the rest, 8Gi by default: the capture container stops copying
a larger cache and fails with `CacheTooLarge`, so a runtime that writes its model into the cache path
does not fill the node's disk or the registry. `0` means no limit.

The capture container stays in the Pod's spec after it ended, as every ephemeral container does, and
uses nothing then. It has no resources of its own: it uses what the runtime leaves of the Pod's CPU
and memory, and counts against no `ResourceQuota` or `LimitRange`. It runs at the lowest CPU
priority, and when the Pod runs out of memory the kernel ends it before the runtime.

With vLLM 0.35 serving Qwen3-4B on an NVIDIA RTX PRO 4500 at 6 requests per second, the capture of
its 32 MB cache took about a second. In the worst case, captures repeated for five minutes used about
one core next to vLLM's one. The median and 99th percentile of the time to first token and of the
time per output token were then at most 6% slower, also with the Pod at a limit of two CPUs.

| Result | What happens |
| --- | --- |
| `Complete` | Later Pods on that GPU model load the cache. |
| `Unchanged`: the runtime wrote nothing new | The next Pod of the revision captures again. See [The capture finds nothing](troubleshooting.md#the-capture-finds-nothing). |
| `Failed` with `CaptureFailed` | The next Pod of the revision captures again. |
| `Failed` with `NoKernels`: files in the cache path, and no compiled kernels among them | The next Pod of the revision captures again. See [The capture finds nothing](troubleshooting.md#the-capture-finds-nothing). |
| `Failed` with `CacheTooLarge`: more than `kernelcache.captureSizeLimit` to pack | The next Pods do not capture again. Move what is not kernels out of the cache path, or raise the limit, then delete the `KernelCacheCapture`. |
| `Failed` with `CaptureRefused`: Kubernetes refused the capture container | The next Pods do not capture again, since they would be refused alike. |
| `Failed` with `ProducerEvicted`: the node evicted the Pod while it captured, such as for its `ephemeral-storage` limit | The next Pods do not capture again, since they could be evicted alike. A `KernelCacheCaptureFailed` event on the Pod says why. Raise the limit, then delete the `KernelCacheCapture`. |

Each Pod captures once: the next Pod is another replica that has not captured, or a new one.

While the next Pods do not capture again, each of them starts without a cache, and a
`KernelCacheSkipped` event on the Deployment or LeaderWorkerSet gives the reason.

A capture fails with `CaptureFailed` when the registry does not take the image (after three tries),
when the capture container does not start within five minutes, for example because its image cannot
be pulled, when it runs out of the Pod's memory, or when it does not finish within an hour. The
`Ready` condition of the `KernelCacheCapture` has the reason. An ephemeral container cannot be
removed, so the kubelet keeps trying to pull an image it could not pull until the Pod ends. The Pod
keeps serving, and only its events show the tries.

The controller needs `update` on `pods/ephemeralcontainers` in the namespaces of the workloads, which
the chart grants. A policy that refuses ephemeral containers, as some do against `kubectl debug`,
fails the capture with `CaptureRefused`. Allow the controller's ServiceAccount, then delete the
`KernelCacheCapture`, and the next Pod captures.

### Let a rollout wait for its cache

A rollout starts the next Pod as soon as the first one is ready, and the capture only begins then. So the
next Pods start without a cache too, until a node has the new one. They do not capture again. With
`minReadySeconds`, the rollout waits after each Pod:

```yaml
spec:
  minReadySeconds: 180
  progressDeadlineSeconds: 1800
  strategy:
    rollingUpdate:
      maxSurge: 1
      maxUnavailable: 0
```

Choose a time that covers the capture and the pull of the cache by a node. `progressDeadlineSeconds`,
ten minutes by default, must cover that and the start of a Pod without a cache.

## Caches that the runtime ignores

To see whether a start used its cache, read
[Did this start use the cache?](troubleshooting.md#did-this-start-use-the-cache)

A cache loads only on its GPU or CPU model, but the runtime decides whether it fits: vLLM uses what
it compiled only when its configuration, versions and hardware lead to the same folder of its cache.
When they do not, vLLM compiles again, and the Pod starts as slowly as without a cache.

The controller checks each Pod that loaded a cache. Once the runtime is ready, it adds the ephemeral
container `kernel-cache-check`, which lists the folders of compiled models that vLLM made in its
cache path (`torch_compile_cache/<hash>` and the ranks in it) and that the cache does not have, counts
the new compiled files of each library, and exits. It needs no registry and changes nothing. The CUDA
driver's cache in `nv/` does not count, since the driver fills it on each start.

A runtime that used the cache gets a Normal event `KernelCacheUsed` on its Pod, which says what the cache
holds and what the runtime added:

```
KernelCacheUsed: The runtime started with KernelCache inference/deepseek-v41: compiled files in the cache: tilelang 10, triton 28; new compiled files: none
```

A runtime compiled again when it made a new folder of compiled models. A cache without any, such as that
of DeepSeek V4.1, is judged by its libraries: the runtime compiled again when it made as many new compiled
files of one as the cache holds of it.

When the runtime compiled again, the controller records a Warning event `KernelCacheIgnored` on the
Pod and on the `KernelCache`, and lists the Pod in `status.ignoredBy`, which keeps the last ten. The
`IGNORED` column says how long ago the last one was found:

```console
$ kubectl get kernelcache qwen-bf16
NAME        STATE   REASON       READY-NODES   NODES   GPU                                            CPU   MOUNTTYPE   PODS-USING   IGNORED   AGE
qwen-bf16   Ready   CacheReady   1             1       NVIDIA RTX PRO 4500 Blackwell Server Edition         oci         1            17s       2m31s
$ kubectl get kernelcache qwen-bf16 -o jsonpath='{.status.ignoredBy[0].message}'
the runtime compiled again: torch_compile_cache/ad15f024cb, torch_compile_cache/torch_aot_compile/7905b1ec…
```

Nothing is replaced, since the cause can be a difference between the nodes, such as another driver.
To capture again, delete the `KernelCache`; the next Pod of the revision on that GPU model captures.

The check sees only the cache path. It does not notice a runtime that compiles again elsewhere, or into
the same files or folders that the cache holds: vLLM 0.35 does on CPUs, where it cannot load the model that it compiled ahead of time, with or
without a kernel cache. Like the capture container, it has no resources of its own. A policy that
refuses ephemeral containers leaves Pods unchecked, and they run as before.

## Multi-node serving with LeaderWorkerSet

A [LeaderWorkerSet](https://lws.sigs.k8s.io) runs one model on several nodes. Each of its groups is a
leader Pod and `size - 1` workers. Each node compiles the kernels of its own ranks, so each place in
a group gets caches of its own: the leader is worker 0, the workers are 1 to `size - 1`. Both ways in
which vLLM runs a group work: its own multi-node mode (`--nnodes`), and Ray.

Annotate both templates as for a Deployment, and give the leader's runtime container a readiness or
startup probe:

```yaml
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
spec:
  leaderWorkerTemplate:
    size: 2
    leaderTemplate:
      metadata:
        annotations:
          local.cache.ai/kernelcache-supported: "true"
          local.cache.ai/kernelcache-model-uri: hf://Qwen/Qwen3-4B
      spec:
        containers:
          - name: vllm
            command: [sh, -c, "vllm serve Qwen/Qwen3-4B --tensor-parallel-size 2 --nnodes $(LWS_GROUP_SIZE)
              --node-rank $(LWS_WORKER_INDEX) --master-addr $(LWS_LEADER_ADDRESS) --port 8000"]
            readinessProbe: {httpGet: {path: /health, port: 8000}}
    workerTemplate:
      metadata:
        annotations: # the same two
      spec:
        containers:
          - name: vllm
            command: [sh, -c, "vllm serve ... --headless"] # the leader's, with --headless
```

A full example, with the commands for Ray, is
[docs/samples/vllm-multinode-kernel-cache.yaml](samples/vllm-multinode-kernel-cache.yaml). For Ray,
note that the `vllm/vllm-openai` image does not include Ray, and that Ray's token authentication
needs the same `RAY_AUTH_TOKEN` in both templates. The first group of a revision captures each place:

```console
$ kubectl get kernelcachecaptures
NAME                                 PHASE      GPU         CPU   WORKER   IMAGE
qwen-kcc-5d8c7f9b6-w0-nvidia-l4      Complete   NVIDIA L4         0        registry.example/inference/kernel-cache-qwen@sha256:…
qwen-kcc-5d8c7f9b6-w1-nvidia-l4      Complete   NVIDIA L4         1        registry.example/inference/kernel-cache-qwen@sha256:…
```

A cache of a group carries the factors `group.size`, `group.workerIndex` and
`group.leaderRuntimeHash`, which identifies the leader's runtime: with Ray, the workers compile what
the leader's runtime tells them.

| Case | What happens |
| --- | --- |
| The leader | Captures once its runtime is ready, as a Pod of a Deployment does. |
| A worker | Captures once its group's leader is ready, since vLLM's leader is ready only after every node of the group compiled. A worker serves nothing, so it needs no probe. |
| The leader's runtime has no readiness or startup probe | The workers do not capture, with the warning `kernel cache capture skipped: container "vllm" of its leader qwen-0 needs a readinessProbe: ...`. |
| The leader does not use the kernel cache | Its workers neither, with the warning `kernel cache skipped: its leader qwen-0 does not use kernel caches: ...`. |
| Ray, in groups of 2 | Each place gets its caches. |
| Ray, in groups of 3 or more | Only the leader gets caches. Ray gives the leader's node the first ranks and orders the other nodes by random IDs, so a worker gets other ranks at each start. Workers whose command runs `ray start` or vLLM's `multi-node-serving.sh worker` start without the kernel cache, with the warning `kernel cache skipped: Ray gives the workers of a group of 3 or more nodes other ranks at each start; ...`. vLLM's own multi-node mode has no such limit. |
| `replicas` above 1 | The first group to reach a place captures it, and the other groups load its cache. |
| Only the leader's template changes | The workers capture again, since their caches depend on the leader's runtime. |
| `size` changes | Every place captures again. |
| The nodes of a group have different GPU models | Each Pod loads, or captures, the cache of its own GPU model. |
| `groupIdentity: Hash` | Works the same. |
| The LeaderWorkerSet is deleted | Its captures go with it, and its `KernelCache`s stay, as those of a Deployment do. |

LWS creates the Pods of a group, so the API server returns the warnings in this table to LWS, not
to you. The webhook also records them as Warning events on the LeaderWorkerSet, with the name of the
Pod: see them in `kubectl describe leaderworkerset <name>`.

The kernel cache never places the Pods of a group. Your scheduler, such as KAI Scheduler, does.

## Signatures

By default (`kernelcache.artifactSecurity.mode: cert`) the controller signs each image that it
captures, and Pods mount only images that passed its check. cert-manager issues the signing
certificate, the Secret `kernelcache-signer` in the controller's namespace, and renews it and its CA.

The signature also says what the image was captured for: its GPU model, its CPU model and its
configuration (`identity.footprints.compatibilityFootprint`). A `KernelCache` passes its check only
when its `spec.artifact` says the same. One that names a captured image for another GPU model, CPU
model or configuration gets `state: Error` with the reason `TargetMismatch`, and Pods start without
it:

```console
$ kubectl get kernelcache qwen-on-6000 -o jsonpath='{.status.verification.message}'
the image was captured for GPU model "NVIDIA RTX PRO 4500 Blackwell Server Edition", not "NVIDIA RTX PRO 6000 Blackwell Server Edition"
```

With `kernelcache.artifactSecurity.mode: none` nothing is signed or checked, and a `KernelCache`
loads on the GPU or CPU model that it names.

- A cache that passed the check once stays usable after the certificate expires or the CA is renewed,
  since its image cannot change. To stop using a cache, delete it.
- A signature passes its first check only while its certificate is valid, by default for 90 days. A
  `KernelCache` that a backup brings back without its status, or that you create for an older image,
  can therefore report `VerificationFailed`. Delete it, and the next Pod of its revision captures
  again.
- The signature of an image captured before v0.7 does not say what the image is for. A `KernelCache`
  that you create for one reports `TargetMismatch`: capture it again.
- When the registry does not answer or does not have the image yet, or the signing Secret is missing,
  the controller signs and checks again every minute.

## Limits and cleanup

A Pod that cannot use or capture a cache starts without it, with an admission warning. Reasons
include:

- a volume of its own at a parent of the cache path, such as `/var/cache`, unless it is an `emptyDir`
  that holds a [cache in `HOME`](#a-cache-in-home);
- a volume other than an `emptyDir` at the cache path itself, such as a PersistentVolumeClaim: the Pod
  loads no cache, so that the linker does not replace the files of other Pods there. It still captures
  one, which Pods of the namespace with the same runtime and model load where they have no such volume;
- an invalid `local.cache.ai/kernelcache-supported` or `local.cache.ai/kernelcache-sidecar-injection`
  value;
- an image without a version tag or digest, for capture;
- a runtime container without a readiness or startup probe, for capture;
- a cache whose registry does not answer or no longer has the image. The node would have to reach the
  registry before the Pod starts, even when it has the image;
- a cache that fits, and that no node with the Pod's GPU or CPU model has ready yet, or can get.

While the controller is down, Pods start without the kernel cache and without a warning.

### A Pod that the kernel cache keeps from starting

The kernel cache only saves time, so a problem with it never keeps a Pod from starting for good. Some
problems show only once the Pod is on its node: the image of a cache disappears from the registry, one
node cannot pull it, or the runtime crashes with it. The volumes of a Pod cannot change, so the
controller deletes such a Pod, and its Deployment or LeaderWorkerSet creates another one. It does so

- one minute after the kubelet reports that the init container `kernel-cache-linker`, or an image volume
  that the webhook added, does not start;
- when the runtime was started four times and crashed each time, before the Pod was ready or within ten
  minutes. The kernel cache may not be the reason. If the next Pod crashes as well, it stays.

The Pods of the revision then start without the kernel cache for ten minutes, and do not capture. After
that the next Pod tries again. A `KernelCacheBlockedPod` event on the Deployment or LeaderWorkerSet
names the Pod, its node and the reason:

```sh
kubectl get events -A --field-selector reason=KernelCacheBlockedPod
```

When the API server refuses a Pod after the webhook changed it, for example because a policy forbids
image volumes, the next Pod of the revision is not changed. A LeaderWorkerSet does not say why a Pod of
it was refused, so its next Pods start without the kernel cache for ten minutes whatever the reason was,
such as a full `ResourceQuota`.

The controller needs `delete` on `pods` for this, which the chart grants. It deletes only Pods that the
kernel cache webhook handled and that have a controller to replace them. It also needs `list` on
`events`, since only an event says that a node evicted a Pod whose containers then ended well.

The init container `kernel-cache-linker` has the requests and limits of CPU, memory and ephemeral
storage of the runtime container, so that whatever admits the runtime, such as a `LimitRange`, a
`ResourceQuota` or the queue of a scheduler, admits it too, and the Pod keeps its QoS class.

The linker and the capture container drop all capabilities and do not allow privilege escalation, so namespaces
that enforce the `restricted` Pod Security Standard accept them. They run as the runtime's user:
the user that the Pod or the runtime container sets, the namespace's UID on OpenShift, and
otherwise root, unless the Pod requires a non-root user. A runtime that runs as root writes some
files with mode `0600`, as vLLM 0.34 and later do with their compiled models. The capture leaves
out the files and directories that it still cannot read, and its log says `Skipping cache file`.

The capture also leaves out symbolic links, sockets and other special files, names that start with
`.wh.`, and the models that Hugging Face downloads when `HF_HOME` is under the cache path. A file
that the runtime writes to gets a minute to settle before it is left out, and the temporary files of a
compilation that has not finished are always left out, such as `<key>.o.tmp.<pid>`. The capture
container's log names them after `Left out of the cache image`. The files in the image keep the time of
their last change, by which FlashInfer knows that it has nothing to compile, and programs can still be
run.

If the runtime's image has a non-root user of its own, set `runAsUser` to its UID, except on
OpenShift. The webhook cannot see the image's user, and a capture container with another UID captures
a cache without the compiled model.

For a test registry without TLS, set `registry.insecure: true`. The container runtime of the
nodes must allow the registry as well.

A cache outlives its Deployment or LeaderWorkerSet, so that the next one with the same runtime and
model starts fast. To remove one, delete its `KernelCache`. The controller then deletes its image and signature
from the registry. On OpenShift it deletes their tags from the image stream instead, and the
cluster's image pruner frees the space. It keeps the image of a `KernelCache` that you created
yourself, an image that another `KernelCache` or an unfinished capture uses, and an image outside
`registry.endpoint`. When a `KernelCache` that you created shares its image with a captured one and is
deleted last, the image stays too. Set `registry.imagePolicy: retain` to keep every image.

The registry must let the controller delete. Distribution (`registry:2`) does so only with
`REGISTRY_STORAGE_DELETE_ENABLED=true`. With `auth.type: none` the registry must allow it without
credentials, and with `pullSecret` the login in the controller's namespace needs the right to delete.
While the registry cannot be reached or fails, or the controller has no login, the `KernelCache` stays
`Terminating` for up to ten minutes. After that, or at once when the registry refuses or its CA is missing, it goes,
with an `ImageDeletionFailed` event that names the image to delete by hand. A namespace that is being
deleted takes no events, so the controller's log names the image as well.

A `KernelCacheCapture` that never got a `KernelCache`, for example because its node group does not exist,
holds its image in the same way: the image goes with the capture, when its workload or namespace is
deleted.

The controller does not create a deleted `KernelCache` again. The next Pod of its revision on that
GPU model that loads no cache captures a new one, once the deletion is done. To stop a workload from
using the kernel cache, remove its opt-in annotation. Nodes keep the image of a deleted cache until the
kubelet's image garbage collection removes it.
