# Upgrade

## From v0.8.2 to v0.8.3

Upgrade the CRD chart first, then `localmodelcache`: the older CRDs refuse the new status value.

**Models can be kept off the node's own disk.** After a reboot without the disk of the models, the node
agent downloaded them into the empty folder, on the node's own disk. With
`localmodelcache.localmodelnode.controller.requireMountedHostPath=true` a node downloads nothing until the disk is
mounted, and its caches show `ModelDiskNotMounted`. It is `false` by default, so nothing changes until
you set it. Before you do, check that each node of your node groups has a disk mounted at the `hostPath`
or above it: the others stop downloading. See
[Keep models off the node's own disk](operations.md#keep-models-off-the-nodes-own-disk).

A script or an alert that reads `status.nodeStatus` of the caches may meet the new value.

## From v0.8.1 to v0.8.2

**A capture without a `KernelCache` now deletes its image.** Its image stayed in the registry when the
workload or the namespace was deleted. The controller now adds the finalizer
`local.cache.ai/kernelcache-image-finalizer` to such a `KernelCacheCapture`, as it does to a
`KernelCache`, also to those from before the upgrade. Images whose capture is already gone stay: delete
them by hand.

Before you go back to an earlier release, set `localmodelcache.kernelcache.registry.imagePolicy: retain`
and wait until this lists nothing, or a deleted `KernelCacheCapture` stays `Terminating`:

```sh
kubectl get kernelcachecaptures,kernelcaches -A -o json | jq -r '.items[] | select(.metadata.finalizers) | "\(.kind) \(.metadata.namespace)/\(.metadata.name)"'
```

Then install the earlier release with `helm upgrade`, still with `retain`, and set the policy back once its
controller runs. `helm rollback` brings the old policy back while the controller of this release still runs,
which adds the finalizers again.

**Uninstalling needs the captures deleted too.** Delete the `KernelCacheCapture`s together with the
`KernelCache`s while the controller still runs, as [Uninstall](operations.md#uninstall) says. Otherwise
their namespaces and the CRD can stay `Terminating`.

## From v0.8.0 to v0.8.1

Upgrade the CRD chart first, then `localmodelcache`.

**A `KernelCache` that only some nodes cannot get is `Degraded`.** Its `status.state` was `Error`, although
Pods on the other nodes load it. **Action required** if a script or an alert looks for `Error`: look for
`Degraded` as well. The `Ready` condition stays `False` for both.

`kubectl get kernelcaches` now shows the reason of the state and how many nodes have the cache.

**vLLM starts from a cache with modules that FlashInfer compiled.** FlashInfer compiles the modules that its
wheels do not bring for the GPU, such as `trtllm_mnnvl_comm` on Hopper GPUs, with which vLLM adds up
tensors across GPUs with the backend `mnnvl`. A start from a cache with such a module stopped with
`Ninja build failed` and `Could not open output file`. Now it loads the module and compiles nothing.

**Action required** for caches from before the upgrade: vLLM starts with them, but FlashInfer compiles these
modules again at each start, which took 90 seconds for that one on 4 CPUs. Delete the `KernelCache`, and the
next Pod captures it again. This lists the caches that hold FlashInfer's kernels:

```sh
kubectl get kernelcachecaptures -A -o custom-columns='NAMESPACE:.metadata.namespace,CACHE:.status.kernelCacheRef.name,KERNELS:.status.runtimeResult.kernels' | grep flashinfer
```

## From v0.7 to v0.8

Upgrade the CRD chart first, then `localmodelcache`.

**The node agent runs on the nodes of your node groups.** The controller now places it by the
`nodeAffinity` of the `LocalModelNodeGroup`s, as it places the kernel cache agent by the
`KernelCacheNodeGroup`s. Until now the agent ran on the nodes labelled `local.cache.ai/node=worker`.
Keep the label where a node group selects it, as the ones in the samples do. It has no other use now.

**Action required** if a node group selects nodes that should not store models, and only the missing
label kept the agent off them: they now get an agent and download the pinned models. Narrow the
group's `nodeAffinity` before the upgrade. This lists the nodes of each group:

```sh
kubectl get localmodelnodegroups -o custom-columns='GROUP:.metadata.name,NODES:.status.nodes[*].name'
```

- The chart values `localmodelcache.localmodelnode.controller.nodeSelector` and `affinity` are gone,
  and ignored when set. `tolerations` stays and applies to all node groups. A `LocalModelNodeGroup`
  can also have `tolerations` of its own.
- A node in no group loses its agent, even with the label. An agent stays, or returns, where the
  `LocalModelNode` still reports models for a group that the node left. It deletes them once their
  caches are gone, and then leaves.
- A node that left its group no longer lists the models that it had not downloaded.
- The controller's role can now read and patch the DaemonSet `localmodelcache-node-agent`.
- With a tool that renders the chart with `helm template`, such as Argo CD, the agent runs on every
  node that has no taint from the first sync until the controller starts.

**Kernel caches are captured once more.** The webhook now also points the caches of TileLang, CuTeDSL,
cuTile, FlashAttention 4, Humming, FlashInfer's DeepGEMM, b12x, QuACK, MiniMax M3's attention and
SGLang's own kernels into the cache path, and places Triton's with `TRITON_CACHE_DIR` instead of
`TRITON_HOME`. The caches that it moves are part of a cache's identity, so the caches captured before the
upgrade do not fit: each workload's Pods start once without their cache, and the next Pod on each GPU or
CPU model captures. Delete the old `KernelCache`s once the new ones are `Ready`. If a workload sets one of
the variables in [Settings of the runtime](kernel-cache.md#settings-of-the-runtime) through `envFrom`, set
it under `env` to keep it.

**vLLM starts faster from its cache.** With `TRITON_HOME`, vLLM 0.35 did not find the Triton kernels of
its sampler in the cache, and compiled them again at every start, which took five to ten seconds.

**FlashAttention 4 now keeps its kernels on disk**, in the cache path. It does not by default, so the
webhook sets `FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED` to `1`. To keep that off, set it to `0` under `env`
in the runtime container.

**Captured caches load where a policy pins image digests.** Where a policy engine replaces the tag of
the runtime's image with its digest after LocalModelCache admits the Pod, as Kyverno's `verifyImages`
does by default, captured caches never loaded. The caches that these workloads capture after the
upgrade do.

**The kernel cache follows `HOME`.** When the runtime container sets `HOME` and no `VLLM_CACHE_ROOT`, its
cache path moves from `/var/cache/vllm` to `$HOME/.cache/vllm` when its cache is captured once more, if the
container can still write to the rest of `$HOME/.cache`. Otherwise it stays, as it does while a variable of
the container points to it, such as `TRITON_CACHE_DIR: /var/cache/vllm/triton`. See
[A cache in HOME](kernel-cache.md#a-cache-in-home).
**Action required** if the container's image or an `envFrom` source uses `/var/cache/vllm`, or its start
script replaces `$HOME/.cache`, which the webhook cannot see: set `VLLM_CACHE_ROOT: /var/cache/vllm` to
keep the path.

**Models that vLLM runs without `torch.compile` get a cache**, such as DeepSeek V4.1. Before, their
capture failed with `NoKernels`. If you set `TRITON_CACHE_DIR` and `TILELANG_CACHE_DIR` to work around it, you can remove
both. Some of these models' kernels are still compiled at every start: see
[Kernels that no cache can hold](kernel-cache.md#kernels-that-no-cache-can-hold).

**You can add kernel caches in the values.** `kernelcache.runtimeCaches` names the caches of libraries that
LocalModelCache does not know yet. The defaults are not in the values, so an upgrade with
`--reuse-values` or with a values file of your own gets the new ones too. See
[Add a cache](kernel-cache.md#add-a-cache).

**A capture that finds no kernels is tried again.** After one that failed with `NoKernels`, the later
Pods of the revision did not capture, and the webhook no longer pointed their caches into the cache
path, until the Pod template changed. Now the next Pod captures again, also where a capture failed
before the upgrade.

**Events say whether a start used its cache.** See
[Did this start use the cache?](troubleshooting.md#did-this-start-use-the-cache)

**The kernel cache never keeps a Pod from starting.** The controller now replaces a Pod that cannot start
with it, such as one whose cache image is gone from the registry, by a Pod without the kernel cache. Its
role can delete Pods for this, and list events, which tell it that a node evicted a Pod. See
[A Pod that the kernel cache keeps from starting](kernel-cache.md#a-pod-that-the-kernel-cache-keeps-from-starting).

**A private CA no longer replaces the public ones.** With
`localmodelcache.storage.caBundleConfigMapName` set, `s3://` and `oci://` downloads trusted only the CAs
of that ConfigMap, so AWS S3 and public registries failed with `CERTIFICATE_VERIFY_FAILED`. They now
trust both, as other downloads did. For S3 to trust only your own CA, name its file on the Secret with
the credentials: `local.cache.ai/s3-cabundle: /etc/ssl/custom-certs/cabundle.crt`.

If you set `kernelcache.mcvImage` to an image of your own, build it from this release: the capture
program of an earlier one still fails for models that vLLM runs without `torch.compile`.

**Action required if you run the capture image yourself:** it no longer has the `buildah` program,
whose build had known vulnerabilities and which captures never used. To create an image in it, run
`mcv --create` with `--builder oci`, which pushes the image to its registry.

**S3 and Azure sources take only their own folder.** `s3://bucket/models/llama` also downloaded
`models/llama-instruct`, and every other name that starts with the same text, into the model's folder.
Now it takes the object of that name or the folder, as `gs://` sources do. A source that relies on
the start of a name, such as `s3://bucket/models/llama-`, finds no model: name the folder. The models
that are on the nodes stay as they are. To drop the extra files, delete the cache and create it again.

**Action required for Azure file shares:** their files are now at the root of the model's folder, as
those of blob containers are. Before, the files of
`https://<account>.file.core.windows.net/share/models/llama` were in `models/llama/` inside it. The
models that are on the nodes stay as they are, so delete the caches of such sources, create them
again, and drop `models/llama/` from the model path of your workloads.

**Credentials and settings of a cache count as given.** `spec.storage.parameters` had no effect
without `spec.storage.key`. A cache with `pvcRef` whose ServiceAccount does not exist imported without
credentials. It now waits and reports `ImportCredentialError`: create the ServiceAccount, or remove
the field.

**You can allow your own private hosts.** Archives, git repositories and Azure storage on a host with
a private address were always refused. List these hosts in the new Helm value
`localmodelcache.storage.allowedPrivateHosts`, see
[Credentials and internal sources](model-cache.md#credentials-and-internal-sources).

The Helm values `enableOciModelSupport`, `ociModelMode` and `storageSecretNameAnnotation` of
`localmodelcache.storage` are gone. They did nothing.

To go back to v0.7, label the nodes again and install the v0.7 charts with `helm upgrade`. Helm
leaves the affinity that the controller set, so remove it afterwards:

```sh
kubectl patch daemonset localmodelcache-node-agent -n localmodelcache --type=json \
  -p '[{"op": "remove", "path": "/spec/template/spec/affinity"}]'
```

## From v0.6 to v0.7

Upgrade the CRD chart first, then `localmodelcache`.

**Kernel caches are captured once more.** A cache now loads only on the GPU model it was made for,
or when it was made without an NVIDIA GPU, on the CPU model it was made on. The caches from before the
upgrade name neither, and load on no node. Each Deployment captures again when its next Pod starts.
Until then, its Pods start without a cache.

Delete the old caches, which deletes their images as well. Their `GPU` and `CPU` columns are empty:

```sh
kubectl get kernelcaches -A
```

A `KernelCache` that you created needs `spec.artifact.gpuModel` for an NVIDIA GPU, or
`spec.artifact.cpuModel` for nodes without one. The artifact cannot be changed, so create it again.
See [GPU models](kernel-cache.md#gpu-models) and [CPU models](kernel-cache.md#cpu-models).

If you set `kernelcache.mcvImage` to an image of your own, build it from this release. The capture
program of an earlier one cannot run in the capture container, nor check Pods.

**A `KernelCache` must say what its image was captured for.** The controller now signs the GPU
model, CPU model and configuration of each image that it captures, and refuses a `KernelCache` that
says otherwise with `TargetMismatch`. The images captured before the upgrade are signed without them,
so a `KernelCache` that you create for one of them fails its check: capture it again. See
[Signatures](kernel-cache.md#signatures).

**Pods that ignore their cache are reported.** Each Pod that loaded a cache gets the short-lived
container `kernel-cache-check` once its runtime is ready. A Pod whose runtime compiled again gets a
`KernelCacheIgnored` event and is listed in the cache's `status.ignoredBy`. See
[Caches that the runtime ignores](kernel-cache.md#caches-that-the-runtime-ignores).

**A short-lived capture container replaces the capture sidecar.** The controller adds it to a Pod
once the runtime is ready, and it exits after the capture. See [Capture](kernel-cache.md#capture).

- Pods that started before the upgrade keep their sidecar. A capture that one of them runs finishes,
  and the controller starts no new capture in them. New Pods capture with the capture container.
- The settings `kernelcache.mcvResources` and `kernelcache.mcvCaptureReadinessTimeoutSeconds` are
  gone, and ignored when set: the capture container has no resources of its own.
- The init container `kernel-cache-linker` now has the runtime container's CPU, memory and ephemeral
  storage requests and limits.
- Capture accepts a readiness or startup probe of any kind, not only an HTTP readiness probe.
- **Action required** if a policy of your cluster refuses ephemeral containers: allow the
  controller's ServiceAccount, or captures fail with `CaptureRefused`.
- If you installed with `kubectl apply` instead of Helm, delete the validating webhook that the
  sidecar used, since `kubectl apply` keeps it:

  ```sh
  kubectl delete validatingwebhookconfiguration kernelcachecapture.local.cache.ai
  ```

**Deleting a namespace deletes the images of its caches.** Before, it could hang for ten minutes and
leave them in the registry. **Action required** if your registry has a CA of its own: create the
ConfigMap that `kernelcache.registry.caConfigMapRef` names in the controller's namespace too, since a
namespace that is being deleted loses its own. Without it, the controller leaves the images, and its
log names them. OpenShift's registry needs nothing. See [Turn it on](kernel-cache.md#turn-it-on).

**The kernel cache captures the runtime's other caches.** The webhook points the CUDA driver's,
Triton's, Inductor's, FlashInfer's and SGLang's caches into the cache path, unless the runtime
container sets them (see [Settings of the runtime](kernel-cache.md#settings-of-the-runtime)). The
caches that it moves are part of a cache's identity, so the caches captured before the upgrade do not
fit: each workload's Pods start once without their cache, and the next Pod on each GPU model captures
the new folders. Pods that started before the upgrade keep their caches. The samples no longer set
`CUDA_CACHE_PATH: /var/cache/vllm/nv`: drop it from your workloads with the upgrade, since they capture
once more anyway. One of these variables that a runtime sets only through `envFrom` is now replaced by
the webhook's, with a warning: set it under `env` to keep it. For vLLM images before 0.11.1, set
`FLASHINFER_WORKSPACE_BASE: /root`, or FlashInfer downloads its cubins again.

**Captures hold at most 8Gi.** Set `kernelcache.captureSizeLimit` to change it, or to `0` for no
limit. A larger cache fails its capture with `CacheTooLarge`. Captures also leave out model weights
(`*.safetensors` and `*.gguf`) and SGLang's data folders wherever they are in the cache path.

**LeaderWorkerSets can use the kernel cache.** See
[Multi-node serving](kernel-cache.md#multi-node-serving-with-leaderworkerset). The controller's role
gains `get` on StatefulSets and `get`, `list` and `watch` on LeaderWorkerSets. The caches of
Deployments do not change. A worker whose group started before the upgrade starts without the kernel
cache until its group starts again, since its leader recorded nothing.

**Hugging Face's offline mode is part of a cache's identity** when the runtime serves a model ID,
since vLLM then keys its compiled models by the path of the model's snapshot. A workload that serves a
model ID and sets `HF_HUB_OFFLINE`, `TRANSFORMERS_OFFLINE`, `HF_HOME`, `HF_HUB_CACHE`,
`HUGGINGFACE_HUB_CACHE` or `XDG_CACHE_HOME` starts once without its cache after the upgrade, and
captures again. A revision whose cache no longer fits its Pods now captures again, as does one whose
`KernelCache` you delete, so you no longer delete its `KernelCacheCapture` for that. The webhook's
warnings to the Pods of a Deployment are now Warning events on the Deployment too. See
[the kernel cache](kernel-cache.md#opt-in-a-deployment).

## From v0.5.1 to v0.6

**Deleting a captured `KernelCache` now deletes its image and signature from the registry.** The
controller adds the finalizer `local.cache.ai/kernelcache-image-finalizer` to each `KernelCache`
that it captured, including those captured before the upgrade. A `KernelCache` you created yourself
is not affected. To keep the images, set `localmodelcache.kernelcache.registry.imagePolicy: retain`.
See [Limits and cleanup](kernel-cache.md#limits-and-cleanup).

The controller's role can now patch `KernelCache`s and, on OpenShift, read image streams and delete
image stream tags. Before you go back to an earlier release, set `imagePolicy: retain` and wait until
the controller removed the finalizers, or a deleted `KernelCache` stays `Terminating`.

## From v0.5.0 to v0.5.1

**Kernel caches are captured once more.** A cache's identity now covers the runtime's options,
environment and user, and ignores how the image and the model are spelled. No cache made before
the upgrade fits the new identity, so each Deployment captures again when its next Pod starts, and
its Pods start without a cache until then. Delete the old `KernelCache`s once the new ones are
`Ready`, and their images in the registry. See [Opt in a Deployment](kernel-cache.md#opt-in-a-deployment).

A Deployment with a `latest` or untagged image is no longer captured: give its image a version tag
or a digest.

The injected containers drop all capabilities, and run as the runtime's user: as root when the
runtime runs as root, unless the Pod requires a non-root user. The controller's role can now patch
`KernelCacheCapture`s, to adopt those that lost their owner, such as after a restore from a backup.

## From v0.4.1 to v0.5

Upgrade the CRD chart first, then `localmodelcache`.

**Action required:** only the caches labelled `local.cache.ai/pinned: "true"` now download to every
node of their groups. Any other model downloads to a node once a Pod that mounts it runs there, and
the Pod waits in `ContainerCreating` until the download ends. The upgrade deletes nothing: each node
keeps the models it holds. Pin the caches that must be on every node before a Pod needs them, for
example those of Deployments that scale out quickly:

```sh
kubectl label localmodelcache <name> local.cache.ai/pinned=true
```

`storageLimit` now counts the models on each node. A full node evicts the models that no Pod on it
uses, by `eviction.policy`, which is `LeastRecentlyUsed` unless you set it. Set `policy: None` to
keep each model on a node until its cache is deleted. See
[Where models download](model-cache.md#where-models-download).

**Action required:** the values of a cache's `status.nodeStatus` changed. `NodeDownloadPending`,
`NodeDownloading`, `NodeDownloaded` and `NodeDownloadError` are now `ModelDownloadPending`,
`ModelDownloading`, `ModelDownloaded` and `ModelDownloadError`, and `ModelOnDemand` is new.
`NodeNotReady` stays. Update the scripts and alerts that read them.

Downloads now write to `<hostPath>/.partial` and move into the model's folder once they finish, so
Pods no longer start on a model that is half downloaded. The node agent now watches the Pods of its
own node and reads PersistentVolumeClaims and PersistentVolumes, which the chart's role grants. The
node groups have a status subresource, and the controller creates Events (`events.k8s.io`).

After a rollback, the older version downloads every model to every node again, and leaves the
`.partial` folders on the nodes: remove them.

## From v0.4.0 to v0.4.1

Upgrade the CRD chart first, then `localmodelcache`.

Download Pods on the nodes now run as the node agent's user, UID 1000, whatever user their image
names, so that the node agent can delete what a custom container downloads. A `container` that sets
its own `runAsUser` keeps it. Folders that a custom container wrote as another user before can stay on
the nodes after their cache is deleted: give them to UID 1000, for example with
`chown -R 1000:1000 /mnt/models/models`.

Creating, changing or deleting a `ClusterStorageContainer` now restarts the downloads of its URIs that
failed or have not started. After the upgrade, those that use a `ClusterStorageContainer` run once
more, and such a shared-PVC import that runs restarts.

`workloadType` now defaults to `localModelDownloadJob`. A `ClusterStorageContainer` created without it
before has `initContainer`, which nothing uses: set it to `localModelDownloadJob`.

The API now refuses a `regex` that is not valid or longer than 1024 characters, and more than 128
`supportedUriFormats`. An invalid regex from before no longer stops every download: the node agent
skips that entry and logs it.

## From v0.3 to v0.4

Upgrade the CRD chart first, then `localmodelcache`. A `ClusterStorageContainer` URI format can now
set `targetPrefix`, `env` and `serviceAccountName`. See
[Custom download container](model-cache.md#custom-download-container).

An entry of `supportedUriFormats` must now set exactly one of `prefix` and `regex`. An existing
`ClusterStorageContainer` that sets both, or neither, keeps working, but no change to its
`supportedUriFormats`, not even a new entry, is accepted until that entry is fixed.
When several `ClusterStorageContainer`s match a URI, the first by name is now used.

## From v0.3.0 to v0.3.1

Upgrade the `localmodelcache` chart. The CRDs did not change.

A Pod that opts into the kernel cache and sets no `VLLM_CACHE_ROOT` now gets it, set to
`/var/cache/vllm`, which its cache is captured from and restored to. Kernel caches captured before
keep their path.

While the controller is down, such Pods now start without the kernel cache instead of being
refused. The capture sidecar now has resource requests and limits, `kernelcache.mcvResources`,
which count against namespace quotas.

## From v0.2 to v0.3

Upgrade the CRD chart first, then `localmodelcache`. Caches and their files stay.

A `LocalModelCache` now creates claims in the namespaces labelled `local.cache.ai/models: enabled`.
See [Share a model between namespaces](model-cache.md#share-a-model-between-namespaces). Nothing
changes for existing caches until you label a namespace.

These are now refused, when a cache is created or gets another node group. Existing caches stay:

- a `LocalModelNamespaceCache` while a PVC it would create exists. Create the cache first, or use
  another name. With `disableVolumeManagement` your own PVCs are not checked.
- a cache whose claim or volume names equal those of another cache. The names are joined with dashes,
  so `a` with the group `b-c` equals `a-b` with the group `c`, and a `LocalModelNamespaceCache` `a` with
  the group `b` in the namespace `c-d` equals one with the group `b-c` in the namespace `d`.

Outside OpenShift the node agent now runs as UID and GID 1000, as the download Jobs do. Run a custom
download container as UID 1000 too, or the node agent cannot delete what it downloads.

Before you roll back to v0.2, stop the workloads that mount claims of a `LocalModelCache`: v0.2 deletes
those claims. The files stay.

## From v0.1 to v0.2

Nothing upgrades in place: v0.2 changes the API group, namespaces and every object name. Helm
would also delete the old CRDs together with all their resources.

1. Save your manifests and stop the workloads that mount caches. Delete the caches, kernel caches
   and node groups while the old controller still runs, so that it can clean up.
2. Uninstall `kserve-localmodel`, then `kserve-localmodel-crd`. Keep CRDs that an upstream KServe
   on the same cluster uses.
3. Install v0.2. Label the nodes `local.cache.ai/node=worker`, and recreate the Secrets,
   ServiceAccounts and CA ConfigMap in `localmodelcache-jobs`.
4. In your manifests, replace `serving.kserve.io` with `local.cache.ai` in `apiVersion` and
   annotations, and the Helm values root `kserve` with `localmodelcache`. Models download again,
   and kernel caches are captured again.

Never run the v0.1 and v0.2 node agents on the same host path: each deletes the model folders it
does not know.
