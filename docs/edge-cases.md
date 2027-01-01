# Edge cases

What LocalModelCache does when things do not go the usual way. Each table pairs a case with what
happens. [Troubleshooting](troubleshooting.md) starts from the symptoms instead, and
[Model cache](model-cache.md) describes the usual way.

Two rules explain most of what follows:

- **Only pinned models go to every node.** Any other model goes to a node when a Pod there mounts
  it, and stays until the node evicts it to make room or its last cache is deleted.
- **A model that a Pod on a node uses, or that a cache pins, is never evicted from that node.** A
  Pod uses a model from the moment it is scheduled until it finishes, `Pending` included.

## Where models go

| Case | What happens |
| --- | --- |
| A cache that is not pinned is created | Nothing downloads. Its `status.nodeStatus` shows `ModelOnDemand` on the nodes of its groups that lack the model, and `status.copies` leaves them out. |
| Nodes already hold the model for another cache of the same source | The new cache shares those copies at once: it shows `ModelDownloaded` there. |
| A Pod that mounts its claim is scheduled to a node | The node agent there counts the Pod, the controller adds the model to the node, and the agent starts a download Job. The Pod waits in `ContainerCreating` and starts at most about two minutes after the download ends. |
| The Pod is deleted before the download ends | The download goes on. The model stays on the node, unused, until it is evicted or its last cache is deleted. |
| Several Pods on one node need the model at once | One download. Each Pod starts once it is complete. |
| Pods on several nodes need it at once | Each node downloads its own copy, at the same time. |
| A Pod mounts the claims of two caches with the same source | They share one folder, so the model counts once on the node. |
| A cache is labelled `local.cache.ai/pinned=true` | Its model downloads to every node of its groups at once and is never evicted. A node without room evicts idle models first, or waits while Pods use them. |
| The label has another value, such as `True` or `yes` | The cache is not pinned. Only `"true"` pins. |
| The label is removed | The nodes keep the model, which can now be evicted. Nodes without it get it when a Pod there needs it. |
| One cache of a source is pinned and another is not | The model goes to every node of the groups where it is pinned, and both caches show its state there. |
| A cache is in several node groups and a node is in more than one of them | The cache counts in the first group in its `nodeGroups` that the node is in, under that group's limit and policy. |
| A node joins a group | It downloads the group's pinned models. The others come when Pods there need them. |
| A node of a group has a taint that neither the group's `tolerations` nor the chart's tolerate | It gets no node agent, so nothing downloads there. Its models stay `ModelDownloadPending`, and Pods that need them wait. |
| A node leaves a group, for example it loses its label | The caches stop listing it. It keeps the models it holds for that group until their caches are deleted or no longer name the group, since Pods that started before may still read them, and finishes the downloads that run. It drops the models it does not have, unless a Pod there waits for them. The node agent stays until the last model is gone from the disk, whatever taints the node gets from its next owner. |
| ... and someone deletes the models from its disk by hand | The agent finds them missing, the controller drops them, and the agent leaves. |
| ... and the agent cannot delete a model, for example files that a download container with its own `runAsUser` wrote | The agent stays, logs an error and tries again. The `LocalModelNode` lists the model in `status.modelStatus` or `status.foundModels` until nothing of it is left. Its folder is not taken for a complete model again. |
| A group's `nodeAffinity` has a term that is not valid, or its `tolerations` an entry that is not | The controller leaves it out, and the rest of the group and the other groups work. An `InvalidNodeAffinity` or `InvalidTolerations` event on the group names it. |
| A group's `tolerations` use the operator `Gt` or `Lt` | They count as not valid: the API server refuses these operators unless the cluster turns them on. |
| A group has no `nodeAffinity` | It has no nodes. |
| A node is `NotReady` | The caches show `NodeNotReady` there for the models it needs and has not downloaded. Models already downloaded stay `ModelDownloaded`, since the files outlive the outage, and the others stay `ModelOnDemand`. |
| A node is deleted from the cluster | The controller deletes its `LocalModelNode` and its download Jobs. Its files stay on its disk. |
| The node registers again with its disk | Its new `LocalModelNode` lists the complete model folders the agent finds on the disk in `status.foundModels`. The controller takes back those of the caches of the node's groups, which count toward `storageLimit` again and are not evicted while the agent lists them. The agent deletes the other folders ten minutes after it found them, once no Pod uses them. |
| ... and a pinned model reaches it before its agent reports | The pinned model may download next to found models that Pods already use, and the node then holds more than `storageLimit` until those Pods stop. |
| A cache names a node group that does not exist | A `LocalModelNamespaceCache` is refused. A `LocalModelCache` is accepted, and the controller skips the group until it is created. |
| A node group is deleted while caches name it | The caches go on with their other groups. Its nodes keep the models they hold for it, and their node agents, until the caches are deleted or no longer name it. |
| The last node group is deleted, or there never was one | The node agent runs on no node, apart from those that still hold models. |

## Room on a node

`storageLimit` caps the models on each node of a group, counting each source once, at the largest
`modelSize` among its caches.

| Case | What happens |
| --- | --- |
| A model fits next to the others | It downloads. |
| It does not fit, and some models on the node are idle | The node evicts models that no Pod there uses and no cache pins, in the order of the group's policy, and only as many as it needs: when the policy takes a small model and then a large one that makes enough room alone, the small one stays. Their caches get an `Evicted` event and show `ModelOnDemand` there. |
| Every other model there is in use or pinned | The model waits. Its caches show `ModelDownloadPending` on that node and get a `WaitingForSpace` event naming the models in the way, and the Pod waits in `ContainerCreating`. The download starts as soon as one of those models becomes idle and can be evicted. |
| The policy is `None` | Nothing is evicted, so the model waits. A pin that does not fit on a node now is refused. |
| The node's agent does not report which models Pods use | Nothing is evicted from the node, whatever the policy. This holds while `usageObservedTime` is unset: during an upgrade from v0.4, or while the agent cannot read the claim of a Pod there. |
| The node lists found models after it registered again | They are not evicted while the agent lists them. |
| A Pod needs two models that do not fit on one node together | It holds the first while it waits for the second, so it never starts. The `WaitingForSpace` event says so when only Pods that have not started use the models in the way. Delete the Pod, raise the limit, or use smaller models. |
| The scheduler places a Pod on a node whose models are all in use | The scheduler does not see the room on a node's disk. The Pod waits there until room frees, even if another node has room. |
| A model is evicted while a Pod that needs it is being scheduled | If the agent sees the Pod before it deletes the folder, it keeps the folder and the controller takes the model back. Otherwise the Pod waits until the model downloads again. |
| `storageLimit` is lowered | Each node evicts idle models that no cache pins until it fits. Models in use or pinned stay, even beyond the limit, and new models wait. |
| `storageLimit` is lowered below the size of one model | That model cannot get room on a node that lacks it, so Pods that need it there wait. Nodes that hold it keep it while it is in use. |
| A cache's `modelSize` grows | As for a lower limit, on the nodes that hold the model. The webhook refuses a size that could never fit. |
| `modelSize` is smaller than the model, or `0` | The count trusts `modelSize`, so the disk can fill. A download that runs out of disk fails with `ModelDownloadError`. |
| A node is in two groups | Each group counts its own caches against its own limit, so together they can exceed either one. Give each group a disk of its own. |
| Two pinned caches are created at the same moment | The webhook checks each against the caches it sees, so both can pass and together exceed the limit. The one that does not fit waits on each node with `WaitingForSpace`. |
| A group's `eviction.policy` is a value the API does not know | Possible only with the minimal CRDs, which do not check it. The group evicts nothing, as with `None`. |
| A model was never used on a node | `LeastRecentlyUsed` counts it from the creation of its newest cache. The other policies break ties by recency. |

## Pods and usage

| Case | What happens |
| --- | --- |
| A Pod that has not started mounts the model | It uses the model, which is not evicted. `modelUsage[].pendingPods` counts it. |
| A Pod finishes, `Succeeded` or `Failed` | It no longer uses the model. When the last Pod stops, `lastUsedTime` is set. |
| A Pod is deleted | It uses the model until it is gone from the API. |
| A Pod mounts a PersistentVolume of your own of the model's folder, or of a folder inside it | It uses the model, as with the claims of the controller. |
| A Pod mounts a volume of the whole host path | It does not count: eviction may delete a model it reads. |
| A Pod mounts the claim without `readOnly: true` | A Pod whose user may write the files can change the model for the other Pods on the node. |
| The agent cannot read the claim or volume of a Pod on its node | Its report is incomplete. It keeps the counts it had, unsets `usageObservedTime` so that nothing is evicted from the node, and deletes no model folder until it can read them. Downloads go on, and the error is in its log. |
| The node agent restarts | The usage stays in the status, and the agent counts the Pods again. |

## Downloads

| Case | What happens |
| --- | --- |
| A download Pod fails | The model shows `ModelDownloadError` on that node from the first failure, while the Job retries its Pod, six times by Kubernetes' default. A retry that succeeds makes it `ModelDownloaded`. Each Pod on the node that waits for the model gets a `ModelDownloadError` Warning event that names the Job, and another one if the Job fails for good. |
| The download Job fails for good | The model is not downloaded again on that node until the Job is deleted, by you or when it expires after `jobTTLSecondsAfterFinished`, one hour by default. |
| Caches of one source name different credentials | They share a folder. When the Jobs of the others have failed, each cache gets a Job of its own, with its own credentials. |
| A `ClusterStorageContainer` is created, changed or deleted | Downloads of the URIs it matches that failed or have not started restart with the new settings. A download that runs finishes with the old ones, and finished downloads are kept. |
| The image pull Secret of an `oci://` cache is missing or not valid | `ModelDownloadError`, without a Job. |
| The ServiceAccount of the credentials is missing | The agent logs it and starts the Job with the credentials it found. The download fails if the source needs them. |
| The CA bundle ConfigMap is missing | The download Pod waits in `ContainerCreating`. |
| The download Pod cannot be scheduled, for example on a tainted node | The model stays `ModelDownloadPending`. The tolerations of the node groups and of the chart apply to the download Jobs too. |
| A download stops halfway, because its Pod was killed or the node rebooted | The partial files stay in `<hostPath>/.partial`, where no workload mounts them. A retry of the Job's Pod writes into the same folder, and a new Job starts from an empty one. |
| The node agent restarts during a download | The Job goes on, and the agent moves the model into place once it succeeds. |
| The agent is down when a download ends | It moves the model into place when it returns, while the Job still exists. Once the Job has expired, the copy is removed and the model downloads again. |
| A model's folder is deleted by hand | The agent downloads it again. |
| Downloads succeed but the folder never appears | After two finished Jobs, the model shows `ModelDownloadError`. This happens when the path of the group's volume is not the node agent's `hostPath`. |
| The disk fills during a download | The Job fails, and the model shows `ModelDownloadError`. |
| The disk of the models is not mounted, and `requireMountedHostPath` is not set | The models download into the folder that the disk goes on, on the node's own disk. Once the disk is mounted, it hides them, and they keep their space. See [Keep models off the node's own disk](operations.md#keep-models-off-the-nodes-own-disk). |
| A download hangs: its Pod runs but writes nothing to the model's folder | After `downloadStallTimeoutSeconds`, 15 minutes by default, the node agent deletes the Pod. Its Job counts a failed attempt and starts another Pod in the same folder: Hugging Face skips the files that are complete but starts an unfinished one over. A download that hangs every time fails its Job, and the model shows `ModelDownloadError`. A Pod that has not started, for example while its image is pulled, is not counted. |
| A cache is deleted while its model downloads | The agent deletes the cache's download Job. If another cache of the source still needs the model on that node, a new download starts for it. Otherwise the partial files are removed. |
| A complete folder is on the disk but its download status was lost | The agent trusts it: only complete downloads become a model's folder. |

## A model disk that is not mounted

With `requireMountedHostPath: true`. See
[Keep models off the node's own disk](operations.md#keep-models-off-the-nodes-own-disk).

| Case | What happens |
| --- | --- |
| A node reboots without its model disk | Its agent deletes the node's download Jobs and touches nothing in the folder. Its caches show `ModelDiskNotMounted`, and Pods that need a model there wait, with an event. Models that it held stay listed, and are not downloaded again once the disk is back. |
| ... and the Job of a download that the reboot stopped starts a Pod before the agent runs | The Pod finds no disk and ends before it writes, and its Job fails. The kubelet leaves an empty `.partial` folder there, owned by root. It does no harm unless you set the value back to `false` without the disk: delete it then, or downloads fail with `operation not permitted`. |
| ... and a model is already on the node's own disk, from before the value was set | It stays there, and Pods on the node can use it. Remove it by hand. |
| ... and a model there has to make room for another | Nothing is evicted until the disk is back. The model waits with a `WaitingForSpace` event. |
| ... and a cache is deleted meanwhile | Its model is deleted once the disk is back. |
| ... and the node registers again meanwhile | Once the disk is back, its agent lists the models it finds in `status.foundModels`, as after any other node that registers again. |
| The disk is unmounted while the agent runs | The agent still sees the old mount. The next download Pod does not and ends before it writes. The agent then reports the disk missing, and restarts once it has run for ten minutes. |
| The disk is mounted at the `hostPath` while the agent runs | The agent goes on within a minute. |
| It is mounted above the `hostPath`, or replaces a disk that the agent still sees | The agent sees it after its next restart, at most ten minutes later. |
| The new disk is empty | Everything the node needs downloads again. The folder must belong to UID and GID 1000, which the chart sees to on OpenShift when the agent's Pod starts. |
| The kubelet's folder is on the same disk as the models | It counts as the node's own disk, since a full one evicts the node's Pods. Leave the value `false`. |

## Caches and claims

| Case | What happens |
| --- | --- |
| A `LocalModelCache` has the source of another `LocalModelCache` | Refused. Two `LocalModelNamespaceCache`s, or one of each kind, can share a source, and then share its folder. |
| The names of two caches give the same claim or volume, such as `a` with group `b-c` and `a-b` with group `c` | The second is refused. |
| A `LocalModelNamespaceCache` would create a claim that exists | Refused, unless the claim is its own from before. A `LocalModelCache` leaves such claims alone and creates its own when the name is free. |
| A cache is deleted while a Pod mounts its claim | Refused until the Pod is gone. A `Pending` or terminating Pod counts. |
| A change removes a node group or a namespace from a cache while a Pod mounts the claim it would delete | Refused. |
| `sourceModelUri`, `storage.parameters`, `pvcRef` or the storage mode changes | Refused: they cannot change. Create another cache. |
| `modelSize` is negative | Refused. |
| A namespace loses the label of a `LocalModelCache`'s selector | Its claims stay `Terminating` until the Pods that mount them finish, and new Pods there cannot use them. Running Pods keep the files. After you restore the label, scale the Deployments there to zero and back. |
| A claim of the controller is deleted by hand | The controller creates it again. |
| A PersistentVolume with the claim's volume name exposes another path | The controller logs an error and leaves the claim out of the status. Delete and recreate the cache. |
| The last cache of a source is deleted | The agents delete its folder from every node, except where a Pod still mounts it through a volume of your own, until that Pod stops. |
| A namespace with a cache is deleted | The cache goes once the Pods that mount its claims are gone, and the namespace with it. |
| `disableVolumeManagement` is set | The controller creates no claims. `status.subPath` gives the model's path in the group's volume, for your own volumes. |

## Shared PVC caches

A `LocalModelNamespaceCache` with `pvcRef` reports in its `Ready` condition. The reasons are listed in
[Troubleshooting](troubleshooting.md#a-shared-pvc-cache-is-not-ready).

| Case | What happens |
| --- | --- |
| The claim does not exist yet | `Ready` is `False` with `PVCNotFound`. The import starts once it exists. |
| The claim is not ReadWriteMany, not a filesystem, or smaller than `modelSize` | `Ready` is `False`, and no import runs. |
| Two caches import the same source into one claim | The second is refused. |
| The import fails | `Ready` is `False` with `ImportFailed`. Delete the import Job to try again. |
| The import Job is gone after it succeeded | The model is imported once more, but only after the Pods that mount the claim stop. `Ready` is `False` with `ReimportBlocked` until then, and those Pods keep reading the files. |
| The claim is deleted and created again with the same name | The model is imported again. |
| The cache is deleted | Allowed at any time. The files stay on the claim. |

## The controller and the node agents

| Case | What happens |
| --- | --- |
| The controller is down | Creating, changing or deleting a cache fails, because its webhooks cannot be reached. Nothing new is placed on nodes, so Pods that need a model their node lacks wait, while Pods whose model is there start. Pods that opt into the kernel cache start without it, with no warning. |
| The controller restarts | Its webhooks refuse for a short while, until it serves them again. Retry. |
| A node agent is down | Nothing downloads, moves into place or is deleted on its node, and its usage report stops changing, so Pods that land there and need a model wait. The agent catches up when it returns. |
| `localModel.jobNamespace` changes | The node agents stop with an error until they are restarted. The download volumes of existing caches stay in the old namespace. |

## Upgrades and rollbacks

[Upgrade](upgrade.md) lists what each version asks you to do. Beyond that:

| Case | What happens |
| --- | --- |
| A node runs an agent from v0.4 during the upgrade | It does not report usage, so nothing is evicted from it until its new agent runs. |
| A v0.4 download stopped halfway, and the node registers again after the upgrade | v0.4 wrote in place, so the agent takes that folder for a complete model. Delete it by hand. |
| You roll back to v0.4 | v0.4 downloads every model to every node again, and leaves the `.partial` folders on the nodes. |

## Kernel cache

| Case | What happens |
| --- | --- |
| A `KernelCacheNodeGroup` has a toleration that is not valid, or one with the operator `Gt` or `Lt` | The controller leaves it out, and the rest of the group and the other groups work. An `InvalidTolerations` event on the group names it. |
| The `nodeSelector` of a `KernelCacheNodeGroup` has a label that is not valid | The group selects no node, and an `InvalidNodeSelector` event on it says why. The other groups work. |
| The Pod is not owned by a Deployment or a LeaderWorkerSet | It starts without the kernel cache, with the warning `kernel cache skipped: the Pod is not owned by a Deployment or a LeaderWorkerSet`. |
| A worker of a LeaderWorkerSet whose leader does not use the kernel cache, or was admitted before LocalModelCache supported LeaderWorkerSets | The worker starts without the kernel cache, with a warning. The next start of the group uses it. |
| A worker of a Ray group of 3 or more nodes | It starts without the kernel cache, with a warning, since Ray gives it other ranks at each start. The leader is cached. |
| A group of a LeaderWorkerSet restarts while it captures, or after its capture failed | The Pods that come back have the same names, but are new Pods: they capture again once they are ready, unless the capture failed with `CacheTooLarge`, `CaptureRefused` or `ProducerEvicted`. |
| LWS is installed after LocalModelCache | LeaderWorkerSets work. The controller watches them only once it restarts. Until then, when the last one in a namespace is deleted, it may keep the registry access it gave there. |
| `local.cache.ai/kernelcache-sidecar-injection` is not `true` or `false` | The Pod starts without the kernel cache. |
| A policy engine replaces the tag of the runtime's image with its digest after the webhook, as Kyverno's `verifyImages` does | The cache counts the image that the Pod was created with, so later Pods load it. |
| A workload whose identity changed, such as by an upgrade, compiles the same files as before | The image is the same, and each identity has its own `KernelCache` for it. The registry keeps the image until the last of them is deleted. |
| A node leaves the cluster while it pulls a kernel cache, or the pull hangs | The other kernel caches go on. The prefetch Job ends after two hours, and a new one tries again if the node still needs the cache. |
| Somebody deletes a `KernelCacheNode` | The controller creates it again at once, and the agent reports the caches of the node again. Pods created before that start without a cache. |
| The Pod has a volume of its own at a parent of the cache path, such as `/var/cache` | The Pod starts without the kernel cache. |
| The container sets `HOME`, and the cache fits there | The cache path is `$HOME/.cache/vllm`. See [A cache in HOME](kernel-cache.md#a-cache-in-home). |
| The container sets `HOME`, and could no longer write to the rest of `$HOME/.cache`, or uses `/var/cache/vllm` itself | The cache path stays `/var/cache/vllm`. If the container has a volume at `HOME`, a `KernelCacheWarning` event says why. |
| A cache was captured in `HOME`, and a Pod with the same `HOME` lacks the `emptyDir` there | The Pod gets the cache at `/var/cache/vllm`. |
| The registry of the cache does not answer | The Pod starts without the kernel cache: the node would have to reach the registry before the Pod starts. Right after a node reboots, Pods skip it until the registry answers. |
| Somebody deletes the image of a cache from the registry | New Pods start without the cache, and the next one captures again once the `KernelCache` is deleted. The `KernelCache` becomes `Error` with `ImageNotFound` within an hour. A Pod that was already created with the cache is replaced after a minute. |
| One node cannot pull a cache that the other nodes have | A Pod that lands there is replaced after a minute, and starts without the cache. The Pods of its revision do the same for ten minutes. |
| No node that a Pod can land on has its cache ready | The Pod starts without the cache and does not capture. A `KernelCacheSkipped` event names the cache. |
| The runtime crashes at each start with the kernel cache | After four crashes the controller replaces the Pod by one without the kernel cache, once in ten minutes. |
| A policy of the cluster refuses the Pods that the webhook changed, such as one against image volumes | The next Pod of the revision is not changed, and starts without the kernel cache. |
| The linker cannot link the cache, for example because the disk of the node is full | The Pod starts without the cache. A `KernelCacheNotLoaded` event on it says why. |
| The node evicts a Pod while it captures | Its capture fails with `ProducerEvicted`, and the next Pods do not capture. |
| The runtime compiles nothing into the cache path | The capture fails with `no compiled kernels found`. The next Pod of the revision captures again. |
| The container is ready before the runtime compiles, for example because its probe always passes | The capture finds nothing, with an event on the Pod. The next Pod captures again, as early. |
| The runtime runs the model without `torch.compile`, as vLLM does DeepSeek V4.1 | The capture takes the kernels of Triton, TileLang and the other libraries in the cache path. |
| A library compiles kernels that it never writes to disk, such as CuTeDSL's `cute.compile` | They are compiled at every start, with or without a cache. |
| The runtime runs as root and writes files with mode `0600` | The capture leaves out the files it cannot read. |
| The cache path holds links or sockets, or a log that the runtime keeps writing to | The capture leaves them out and packs the rest. |
| `HF_HOME` is under the cache path | The capture leaves out the downloaded models. |
| The Deployment or LeaderWorkerSet is deleted | Its kernel caches stay, for the next workload with the same runtime and model. |
| It is deleted and created again, and its capture has no `KernelCache` yet | The old capture goes, once the registry deleted its image. Then the first new Pod that is ready captures again. |
| A `KernelCache` names a captured image with another `gpuModel`, `cpuModel` or compatibility footprint | It fails its check with `TargetMismatch`, and Pods start without it. |
| `kernelcache.runtimeCaches` has an entry that cannot work, in a ConfigMap that Helm did not write | The entry has no effect, and a `KernelCacheWarning` event on each workload says why. The other caches keep working. Helm refuses such an entry. |
| The runtime loads a cache and compiles again anyway | The Pod keeps the cache and runs. A `KernelCacheIgnored` event and the cache's `status.ignoredBy` report it. |
