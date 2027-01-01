# Reference

The API group is `local.cache.ai/v1alpha1`. `kubectl explain <kind>.spec` describes every field of a
kind.

## Resources

| Kind | Scope | Short name | `kubectl get` columns | Written by |
| --- | --- | --- | --- | --- |
| `LocalModelNodeGroup` | cluster | | Limit, Used, Eviction | you; the controller writes its status |
| `LocalModelCache` | cluster | | SubPath | you; the controller writes its status |
| `LocalModelNamespaceCache` | namespace | | SubPath | you; the controller writes its status |
| `ClusterStorageContainer` | cluster | | | you |
| `LocalModelNode` | cluster | | | the controller writes its spec, the node agent its status |
| `KernelCacheNodeGroup` | cluster | `kcng` | | you |
| `KernelCache` | namespace | `kc` | State, GPU, CPU, MountType, Pods-Using, Ignored | the controller |
| `KernelCacheCapture` | namespace | `kcc` | Phase, GPU, CPU, Worker, Image | the controller |
| `KernelCacheNode` | cluster | `kcn` | GPU, Ready, Preparing, Error, Pods-Using | the kernel cache agent |

## Status of a cache

`LocalModelCache` and `LocalModelNamespaceCache` share their status.

| Field | Holds |
| --- | --- |
| `nodeStatus` | The state of the model on each node of the cache's groups, by node name. |
| `copies.available` | The nodes where it is `ModelDownloaded`. |
| `copies.failed` | The nodes where it is `ModelDownloadError`. |
| `copies.total` | The nodes that hold the model or must download it, those not ready included. Nodes where it is `ModelOnDemand` are not counted. |
| `persistentVolumeClaims` | The claims that expose the model: `<cache>-<node group>` for a namespace cache, `<namespace>/<cache>-<node group>` for each selected namespace of a cluster cache, or `pvcRef`. |
| `subPath` | The model's folder in the node group's volume or in the shared claim, `models/<storage key>`. Mount it with `subPath` from `pvcRef` or from a volume of your own. The claims that the controller creates are rooted at the model's folder already: mount them without `subPath`. A `LocalModelNamespaceCache` with such claims leaves it empty. |
| `conditions` | `Ready`, for a cache with `pvcRef`. Its reasons are in [Troubleshooting](troubleshooting.md#a-shared-pvc-cache-is-not-ready). |
| `sharedPVCImport` | The claim UID and time of the last successful import, for a cache with `pvcRef`. |

| `nodeStatus` value | Means |
| --- | --- |
| `ModelOnDemand` | The model is not on the node, and no Pod there needs it. It downloads there when a Pod there mounts it. |
| `ModelDownloadPending` | The node needs the model, because a Pod there uses it or a cache pins it, and the download has not started: it waits for its Job, or for room on the node. |
| `ModelDownloading` | The model is downloading to the node. |
| `ModelDownloaded` | The model is on the node. |
| `ModelDownloadError` | A download to the node failed. Its Job may still be retrying. |
| `ModelDiskNotMounted` | The node needs the model or had it, and the disk of its models is not mounted. Only with `requireMountedHostPath`. |
| `NodeNotReady` | The node is not ready, and the model is not known to be on it. |

## Status of a node group

| Field | Holds |
| --- | --- |
| `used` | The `modelSize` of the group's models on its fullest node, counting each source once. Models that are downloading count. |
| `available` | `storageLimit` minus `used`: the room left on every node, or zero when a node is over the limit. |
| `nodes[].name`, `nodes[].used` | The space the group's models take on each node. |

## LocalModelNode

The controller keeps one for each node of a group, named after the node, and deletes it when the
node leaves the cluster.

| Field | Holds |
| --- | --- |
| `spec.localModels[]` | The caches whose models the node holds or downloads: `modelName`, `namespace` for a namespace cache, `sourceModelUri`, `nodeGroup`, and the credentials to download with. |
| `status.modelStatus` | The download state of each cache, by `<cache>` or `<namespace>/<cache>`: `ModelDownloadPending`, `ModelDownloading`, `ModelDownloaded` or `ModelDownloadError`. |
| `status.modelUsage[]` | For each model folder, by `storageKey`: `pods`, the Pods on the node that have not finished and mount it; `pendingPods`, those of them that have not started; `lastUsedTime`, when the last of them stopped; `useCount`, how many times a Pod started to use it while no other did. |
| `status.usageObservedTime` | When the node agent last changed `modelUsage`. Unset while it cannot tell which models some Pods use, and then nothing is evicted from the node. |
| `status.foundModels[]` | Complete model folders on the disk that the spec does not list, by `storageKey`, with `foundTime`: those the agent found when the node registered again, and those that Pods still use. |
| `status.conditions[]` | `ModelDiskMounted`, only with `requireMountedHostPath`. `True` with the reason `ModelDiskMounted`, or `False` with `ModelDiskNotMounted` while the models would go to the node's own disk. Meanwhile `usageObservedTime` is unset, and `modelStatus` and `foundModels` tell what was on the missing disk. |

## Events

The controller records these events on the caches of a model, with the node as the related object.
Events of a `LocalModelCache` are in the `default` namespace.

| Reason | Type | Message |
| --- | --- | --- |
| `Evicted` | Normal | `Removed from node <node> to make room for <models> (LocalModelNodeGroup <group>, policy <policy>)`, or `Removed from node <node> to bring it within the storageLimit <limit> of LocalModelNodeGroup <group> (policy <policy>)`. |
| `WaitingForSpace` | Warning | `No room on node <node> within the storageLimit <limit> of LocalModelNodeGroup <group>`, followed by the reason. See [A model waits for room](troubleshooting.md#a-model-waits-for-room-waitingforspace). |

The controller records these events while it places the node agent and the kernel cache agent. Those of a
node group are in the `default` namespace.

| Object | Reason | Type | Message |
| --- | --- | --- | --- |
| `LocalModelNodeGroup` | `InvalidNodeAffinity` | Warning | `The node agent is placed without what is not valid:`, followed by each term of the group's `nodeAffinity` that the API server would refuse, and why. |
| `LocalModelNodeGroup`, or the DaemonSet of the node agent for the chart's `tolerations` | `InvalidTolerations` | Warning | The same for each entry of `tolerations`. The download Jobs run without them too. |
| `KernelCacheNodeGroup` | `InvalidNodeSelector` | Warning | `The kernel cache agent is placed without what is not valid:`, followed by each label of the group's `nodeSelector` that the API server would refuse, and why. The group selects no node. |
| `KernelCacheNodeGroup` | `InvalidTolerations` | Warning | The same for each entry of `tolerations`. The prefetch Jobs run without them too. |

The events of the kernel cache:

| Object | Reason | Type | When |
| --- | --- | --- | --- |
| `KernelCache` | `RuntimeImagePrefetchFailed` | Warning | The runtime image could not be pulled onto the nodes ahead of the Pods. |
| `KernelCache` and Pod | `KernelCacheIgnored` | Warning | The runtime of the Pod compiled again although it loaded the cache, so the cache does not fit it. The message names the Pod, its node and what was compiled. See [Caches that the runtime ignores](kernel-cache.md#caches-that-the-runtime-ignores). |
| `KernelCache` or `KernelCacheCapture` | `ImageDeleted` | Normal | The `KernelCache`, or a capture that had none, was deleted, and with it its image and signature in the registry. |
| `KernelCache` or `KernelCacheCapture` | `ImageRetained` | Normal | The object was deleted, and its image stays, because another `KernelCache` uses it, or a capture that has no `KernelCache` yet. The message names it. |
| `KernelCache` or `KernelCacheCapture` | `ImageDeletionFailed` | Warning | The object was deleted, and its image is still in the registry. The message says why. See [Troubleshooting](troubleshooting.md#a-kernelcache-stays-terminating-or-its-image-stays-in-the-registry). |
| Deployment or LeaderWorkerSet | `KernelCacheSkipped` | Warning | A Pod starts without a kernel cache, or does not capture one. The message says why. |
| Deployment or LeaderWorkerSet | `KernelCacheBlockedPod` | Warning | A Pod did not start with the kernel cache, and the controller replaced it by one without. The message names the Pod, its node and the reason. See [A Pod that the kernel cache keeps from starting](kernel-cache.md#a-pod-that-the-kernel-cache-keeps-from-starting). |
| Deployment or LeaderWorkerSet | `KernelCacheWarning` | Warning | The Pod gets its kernel cache, but a setting of its container can keep it from fitting: a model ID in offline mode without a commit, or variables from `envFrom` that the webhook overrides. Or the cache is not in the volume that the container has at `HOME`, or an entry of `kernelcache.runtimeCaches` has no effect. |
| `KernelCacheCapture` | `InvalidRequestedNodeGroup`, `ProducerNodePending`, `AmbiguousNodeGroup`, `NoMatchingNodeGroup`, `InvalidDefaultNodeGroup` | Warning | The capture cannot tell which `KernelCacheNodeGroup` its cache belongs to. |
| `KernelCacheCapture` | `CaptureNotUsed` | Warning | The capture was not created by the controller for its revision, so no Pod captures into it. |
| `KernelCacheCapture` | `KernelCacheDeleted` | Normal | Its `KernelCache` was deleted, and the controller does not create it again. |
| Pod | `KernelCacheUsed` | Normal | The runtime started with the cache that the Pod loaded. The message counts the compiled files of the cache and the new ones by library. |
| Pod | `KernelCacheCheckFailed` | Warning | The check could not tell whether the runtime used the cache. The message says why. |
| Pod | `KernelCacheCaptured` | Normal | The Pod captured what its runtime compiled. The message counts the compiled files by library. |
| Pod | `KernelCacheNotCaptured` | Warning | The capture found nothing in the cache path of the Pod. See [The capture finds nothing](troubleshooting.md#the-capture-finds-nothing). |
| Pod | `KernelCacheCaptureFailed` | Warning | The capture of the Pod failed. The message says why. |
| Pod | `KernelCacheNotLoaded` | Normal | The caches that fit the Pod are for other GPU models than its node has. The message names them. |
| Pod | `KernelCacheNotLoaded` | Warning | The Pod's GPU model is not known, so it loads no cache and captures none. The message says why. See [GPU models](kernel-cache.md#gpu-models). |
| `KernelCacheNode` | `ConfigError` | Warning | The kernel cache agent cannot read its settings in the `localmodelcache-config` ConfigMap. |
| `KernelCacheNode` | `ReconcileError` | Warning | The kernel cache agent failed to reconcile the node. |
| `KernelCacheNode` | `ImageValidationError` | Warning | The agent could not check that the images of the caches are still on the node. |

The node agent records this event on a Pod that has not started and waits for a model whose download
to its node failed, with the download Job, if there is one, as the related object. A Pod gets it once
for each cause.

| Reason | Type | Message |
| --- | --- | --- |
| `ModelDownloadError` | Warning | `Waits for the model <cache> (<sourceModelUri>), whose download to node <node> failed:`, followed by the cause: a Pod of the Job failed and the Job retries, the Job failed with its reason, the Jobs succeeded but the folder did not appear, or the agent cannot start the Job. See [A model shows ModelDownloadError](troubleshooting.md#a-model-shows-modeldownloaderror). |

With `requireMountedHostPath`, the node agent also records these:

| Object | Reason | Type | When |
| --- | --- | --- | --- |
| `LocalModelNode` | `ModelDiskNotMounted` | Warning | The disk of the models went missing. The message says what the `hostPath` is on. In the `default` namespace. |
| `LocalModelNode` | `ModelDiskMounted` | Normal | The disk is back. The message names it. |
| Pod | `ModelDiskNotMounted` | Warning | The Pod waits for a model, and the disk of the models is missing on its node. |

The kubelet records `FailedMount` on a Pod that waits for its model to download.

## Labels and annotations

| Key | On | Effect |
| --- | --- | --- |
| `local.cache.ai/node: worker` | Node | The node groups in the samples select it. It has no meaning of its own: a node group can select any label. |
| `local.cache.ai/pinned: "true"` | Cache | The model goes to every node of the cache's groups and is never evicted. |
| `local.cache.ai/models: enabled` | Namespace | A `LocalModelCache` without `namespaceSelector` creates its claims there. |
| `local.cache.ai/s3-endpoint`, `s3-region`, `s3-usehttps`, `s3-verifyssl`, `s3-usevirtualbucket`, `s3-useaccelerate`, `s3-useanoncredential`, `s3-cabundle`, `s3-cabundle-configmap` | Secret | S3 settings of the credentials. |
| `local.cache.ai/kernelcache-supported`, `kernelcache-model-uri`, `kernelcache-container`, `kernelcache-nodegroup`, `kernelcache-sidecar-injection` | Pod template | Opt a Deployment, or both templates of a LeaderWorkerSet, into the kernel cache. See [Kernel cache](kernel-cache.md#opt-in-a-deployment). |

Download Jobs carry the labels `model` (the cache), `modelNamespace` (for a namespace cache), `node`
and `storageKey`. Values longer than 63 characters are shortened and end with a hash.

## Names

| What | Name |
| --- | --- |
| Claim of a cache on a node group | `<cache>-<node group>`, in the cache's namespace, or in each namespace a `LocalModelCache` selects. |
| Download Job | `<cache>-<node>-<random suffix>`, in `localmodelcache-jobs`. |
| Shared-PVC import Job | `<cache>-import`, shortened for long names, in the cache's namespace. |
| `LocalModelNode` | The node's name. |
| Controller and webhooks | Deployment `localmodelcache-controller-manager`, in `localmodelcache`. |
| Node agent | DaemonSet `localmodelcache-node-agent`, in `localmodelcache`. The controller sets its node affinity and tolerations from the node groups. |
| Kernel cache agent | DaemonSet `localmodelcache-kernelcache-agent`, in `localmodelcache`. |
| Settings | ConfigMap `localmodelcache-config`, in `localmodelcache`. See [Install](install.md#settings). |

## Folders on a node

| Path | Holds |
| --- | --- |
| `<hostPath>/models/<storage key>` | A complete model. The claims of the cache are rooted here. |
| `<hostPath>/.partial/<storage key>` | A download in progress. It moves to `models/` once its Job succeeds. |
| `<hostPath>/.partial/<storage key>.deleted` | A model that the node agent deletes. |

`<hostPath>` is `localmodelcache.localmodelnode.controller.hostPath`, `/mnt/models` by default and
`/var/mnt/models` on OpenShift. It must be the path of the node groups' volumes.

The storage key is the first 16 hex digits of the SHA-256 of `sourceModelUri`. When the cache sets
`storage.parameters`, it is a hash of both. Caches with the same key share the folder.

## Timers and limits

| What | Value | Set by |
| --- | --- | --- |
| How often the node agent checks its models when nothing happens | 60 seconds | `localmodelcache.localmodel.agent.reconcilationFrequencyInSecs` |
| How long a finished download Job stays | one hour | `localmodelcache.localmodel.jobTTLSecondsAfterFinished` |
| Retries of a download Pod in its Job | six | Kubernetes' default `backoffLimit` |
| How long a download Pod may write nothing to the model's folder before the node agent restarts it | 15 minutes; 0 turns it off | `localmodelcache.localmodel.agent.downloadStallTimeoutSeconds` |
| Whether models go only to a mounted disk, never to the node's own | `false` | `localmodelcache.localmodelnode.controller.requireMountedHostPath` |
| How often the node agent restarts while that disk is missing | ten minutes | fixed |
| Finished downloads without a model folder before `ModelDownloadError` | two | fixed |
| How long a found folder of no cache of the node's groups stays | ten minutes, once no Pod uses it | fixed |
| How long a Pod waits for its mount after the download ends | up to about two minutes | the kubelet's retry delay |
| Storage key | 16 hex digits | fixed |
