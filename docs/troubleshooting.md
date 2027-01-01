# Troubleshooting

Find what you see in the list below, then follow its checks in order. [Edge cases](edge-cases.md)
tells what LocalModelCache does in each unusual case, and [Reference](reference.md) lists every status
value and event.

- [A Pod waits in `ContainerCreating`](#a-pod-waits-in-containercreating)
- [A model stays `ModelDownloadPending`](#a-model-stays-modeldownloadpending)
- [A model shows `ModelDownloadError`](#a-model-shows-modeldownloaderror)
- [A node shows `ModelDiskNotMounted`](#a-node-shows-modeldisknotmounted)
- [A model shows `ModelOnDemand` on the node of a Pod that needs it](#a-model-shows-modelondemand-on-the-node-of-a-pod-that-needs-it)
- [A model waits for room: `WaitingForSpace`](#a-model-waits-for-room-waitingforspace)
- [Nothing is evicted from a full node](#nothing-is-evicted-from-a-full-node)
- [Models are evicted and downloaded again and again](#models-are-evicted-and-downloaded-again-and-again)
- [A node holds more than `storageLimit`](#a-node-holds-more-than-storagelimit)
- [The webhook refuses a cache](#the-webhook-refuses-a-cache)
- [The webhook warns about a cache](#the-webhook-warns-about-a-cache)
- [A cache cannot be deleted, or stays `Terminating`](#a-cache-cannot-be-deleted-or-stays-terminating)
- [A claim is missing, or stays `Terminating`](#a-claim-is-missing-or-stays-terminating)
- [A node has no node agent](#a-node-has-no-node-agent)
- [Permission denied on the host path](#permission-denied-on-the-host-path)
- [Files stay on a node](#files-stay-on-a-node)
- [A Deployment exceeds its progress deadline](#a-deployment-exceeds-its-progress-deadline)
- [A shared PVC cache is not `Ready`](#a-shared-pvc-cache-is-not-ready)
- [The kernel cache is not used](#the-kernel-cache-is-not-used)

## Gather the facts

Most problems show in four places: the cache's status, the node's `LocalModelNode`, the events, and the
logs of the node agent on the node concerned.

```sh
# The cache: where its model is, and its events
kubectl get localmodelnamespacecache <cache> -n <namespace> -o yaml
kubectl get events -n <namespace> --field-selector involvedObject.name=<cache>
# A LocalModelCache has no namespace: its events are in default
kubectl get localmodelcache <cache> -o yaml
kubectl get events -n default --field-selector involvedObject.name=<cache>

# The node: what it holds, downloads, and which models its Pods use
kubectl get localmodelnode <node> -o yaml

# The node group: its limit and the space used on each node
kubectl get localmodelnodegroup <group> -o yaml

# The download Jobs of a node, and their logs
kubectl get jobs -n localmodelcache-jobs -l node=<node>
kubectl logs -n localmodelcache-jobs job/<job name>

# The node agent of a node, and the controller
kubectl get pods -n localmodelcache -o wide -l control-plane=localmodelcache-node-agent --field-selector spec.nodeName=<node>
kubectl logs -n localmodelcache <agent pod>
kubectl logs -n localmodelcache deployment/localmodelcache-controller-manager
```

A model's folder is named by its storage key. For a cache without `storage.parameters`, it is the
first 16 hex digits of the SHA-256 of `sourceModelUri`:

```sh
printf '%s' '<sourceModelUri>' | sha256sum | cut -c1-16
```

## A Pod waits in `ContainerCreating`

Look at its events first:

```sh
kubectl describe pod <pod> -n <namespace>
```

`MountVolume.SetUp failed ... hostPath type check failed: <hostPath>/models/<storage key> is not a
directory` means that the model is not on the node yet. That is how a Pod waits for its download.
Other mount errors, such as a claim that does not exist, have nothing to do with the download.

A `ModelDownloadError` Warning event from `localmodelcache-node-agent` means that the download of the
model to the Pod's node failed. It names the cache, the source and the download Job, and says why:
see [A model shows `ModelDownloadError`](#a-model-shows-modeldownloaderror). The Pod keeps waiting, and
starts once a later download succeeds.

A `ModelDiskNotMounted` Warning event means that the disk of the models is missing on the Pod's node: see
[A node shows `ModelDiskNotMounted`](#a-node-shows-modeldisknotmounted).

Then look at the state of the model on the Pod's node, in the `status.nodeStatus` of the cache whose
claim the Pod mounts:

| State on the Pod's node | Means | Next |
| --- | --- | --- |
| `ModelDownloading` | The download runs. | Wait. Follow it in the logs of the node's download Job. A download Pod that writes nothing to the model's folder for 15 minutes is restarted. |
| `ModelDownloadPending` | The node needs the model, and its download has not started. | [A model stays `ModelDownloadPending`](#a-model-stays-modeldownloadpending). |
| `ModelDownloadError` | The download failed. | [A model shows `ModelDownloadError`](#a-model-shows-modeldownloaderror). |
| `ModelOnDemand` | The controller does not know that a Pod there needs the model. | [A model shows `ModelOnDemand` on the node of a Pod that needs it](#a-model-shows-modelondemand-on-the-node-of-a-pod-that-needs-it). |
| `ModelDownloaded` | The model is on the node. | The kubelet retries a mount with a growing delay, up to about two minutes: wait that long. If the Pod still waits, read its newest `FailedMount` event: it may wait for another volume, such as a second model. |
| `ModelDiskNotMounted` | The disk of the models is missing on the node. | [A node shows `ModelDiskNotMounted`](#a-node-shows-modeldisknotmounted). |
| `NodeNotReady` | The node is not ready. | Fix the node. |
| The node is not listed | The node is in no group of the cache, for example because it lost its label after the Pod was scheduled. | Check the group's `nodeAffinity` and the node's labels. |

A Pod that mounts several models starts only once all of them are on its node.

## A model stays `ModelDownloadPending`

| Cause | Check | Fix |
| --- | --- | --- |
| It waits for room on the node | A `WaitingForSpace` event on the cache | [A model waits for room](#a-model-waits-for-room-waitingforspace). |
| The node has no node agent | No agent Pod on the node | [A node has no node agent](#a-node-has-no-node-agent). |
| The download Pod cannot start: a taint, missing resources, or an image that cannot be pulled, as in an air-gapped cluster | `kubectl get pods -n localmodelcache-jobs -o wide`, and the events of the Pod | Add the taint to the node group's `tolerations`, which also apply to the downloads, or make the download image available. |
| The download Pod waits for the CA bundle ConfigMap | The Pod is in `ContainerCreating` with a `FailedMount` event that names the ConfigMap | Create it in `localmodelcache-jobs`, with the key `cabundle.crt`. |
| The agent cannot create the Job, for example because of a quota in the job namespace | `Failed to launch download Job` in the agent's log | Fix what the error names. |
| A `ClusterStorageContainer` changed, and the agent waits for the old Job to go | `Replacing a download Job made with other ClusterStorageContainer settings` in the agent's log | Wait: the next download starts once the old Job and its Pod are gone. |

## A model shows `ModelDownloadError`

The state appears from the first failure of a download, while its Job retries its Pod a few times. A
retry that succeeds clears it. Find the Job of the model on the node, and read its log:

```sh
kubectl get jobs -n localmodelcache-jobs -l model=<cache>,node=<node>
kubectl logs -n localmodelcache-jobs job/<job name>
```

For a `LocalModelNamespaceCache`, add `modelNamespace=<namespace>` to the selector.

| Cause | Sign | Fix |
| --- | --- | --- |
| The URI is wrong, or the model does not exist | The log says it was not found | Create a cache with the right `sourceModelUri`: it cannot change. |
| Credentials are missing or wrong | The log shows an authentication or permission error | See [Credentials](model-cache.md#credentials-and-internal-sources). They belong in `localmodelcache-jobs`. |
| The image pull Secret of an `oci://` cache is missing or not a `kubernetes.io/dockerconfigjson` Secret | No Job; the agent's log says why | Create the Secret in `localmodelcache-jobs`. |
| The server's certificate is not trusted | The log shows a TLS error | Set `localmodelcache.storage.caBundleConfigMapName` and create the ConfigMap. |
| The source has a private address | The log shows `HTTP storage URI targets a blocked host or IP` | Add the host to `localmodelcache.storage.allowedPrivateHosts`. See [Credentials and internal sources](model-cache.md#credentials-and-internal-sources). |
| The disk is full | The log shows `No space left on device` | `modelSize` is smaller than the model, or the disk is smaller than `storageLimit`. Fix them, and free room on the node. |
| The download ran out of memory | The Pod was `OOMKilled` | Raise `localmodelcache.storage.resources.limits.memory`. |
| The Jobs succeed, but the model's folder never appears | Two finished Jobs | The group's volume path and the node agent's `hostPath` differ, so the download writes where the agent does not look. Make them the same. |
| A custom download container fails | Its own log | See [Custom download container](model-cache.md#custom-download-container). It runs as UID 1000. |
| The download hangs | `Restarting a download Pod that wrote nothing to its folder` in the node agent's log, once for each attempt | Check the network from the node to the source. If a source or a custom container is quiet for longer by design, raise `localmodelcache.localmodel.agent.downloadStallTimeoutSeconds`. |

After you fix the cause, delete the failed Job. The node agent starts a new one. Otherwise it tries
again only once the Job expires, after `jobTTLSecondsAfterFinished` (one hour by default). Creating,
changing or deleting a `ClusterStorageContainer` restarts the failed downloads of its URIs.

```sh
kubectl delete job -n localmodelcache-jobs <job name>
```

## A node shows `ModelDiskNotMounted`

`requireMountedHostPath` is `true`, and the node agent's `hostPath` is on the node's own disk. Nothing
downloads to the node until that changes. The `ModelDiskMounted` condition of its `LocalModelNode` says
what the folder is on:

```sh
kubectl get localmodelnode <node> -o jsonpath='{.status.conditions[?(@.type=="ModelDiskMounted")].message}'
findmnt --target <hostPath>   # on the node
```

| Cause | Fix |
| --- | --- |
| The disk was not mounted when the node started, or is broken | Mount it. On OpenShift, look at the mount unit of its MachineConfig: `systemctl status var-mnt-models.mount` for `/var/mnt/models`. |
| `findmnt` shows the disk, and the node still shows `ModelDiskNotMounted` | Wait up to ten minutes for the node agent to restart, or delete its Pod. A container does not see every disk that is mounted after it started. |
| The `hostPath` has a symbolic link in it | Use the path that `readlink -f` shows, in the node groups too. |
| The message names the disk that the kubelet uses | The models share a disk with the kubelet. Give them one of their own, or set `requireMountedHostPath: false`. |
| The node has one disk by design | Set `requireMountedHostPath: false`. It applies to the nodes of all node groups. |

Models that downloaded to the node's own disk before stay there:
[clear them](operations.md#clear-models-off-the-nodes-own-disk) before you mount the disk.

## A model shows `ModelOnDemand` on the node of a Pod that needs it

The node agent reports the Pods of its node that use each model in `status.modelUsage` of its
`LocalModelNode`, and the controller places the model from that.

1. Check that the node runs a node agent: [A node has no node agent](#a-node-has-no-node-agent).
2. Check that `status.modelUsage` of the node's `LocalModelNode` lists the model's storage key with
   `pods` above zero. If it does not, read the agent's log for errors about the Pod's claim, such as
   `get claim <namespace>/<claim>`.
3. Check that the Pod mounts a claim of the cache, `<cache>-<node group>`, or your own volume of the
   model's folder. A volume of the whole host path does not count.
4. Check that the Pod has not finished. A `Succeeded` or `Failed` Pod no longer needs the model.

## A model waits for room: `WaitingForSpace`

The controller records a `WaitingForSpace` warning on the caches of a model that needs room on a node
and cannot get it. The message starts with
`No room on node <node> within the storageLimit <limit> of LocalModelNodeGroup <group>`, and goes on
with the reason:

| The message goes on with | Means | Fix |
| --- | --- | --- |
| `, whose eviction policy is None. On the node: <models>` | The group never evicts. | Delete caches that the node no longer needs, raise `storageLimit`, or choose another policy. |
| `: its node agent does not report which models all Pods use, so nothing is evicted. On the node: <models>` | The node agent is from v0.4, or cannot read the claim of a Pod on the node. | Upgrade the agent, or read its log and fix what it cannot read, usually its RBAC. |
| `: the disk of its models is not mounted, so nothing is evicted. On it: <models>` | The node has no disk for its models. | [A node shows `ModelDiskNotMounted`](#a-node-shows-modeldisknotmounted). |
| `, even after evicting every model that no Pod there uses` | The model is larger than `storageLimit` by itself, for example after the limit was lowered. | Raise `storageLimit`. |
| `. In use or pinned there: <models>` | The models in the way are used by Pods on the node, pinned, or found on the disk after the node registered again. | Wait for Pods to stop, unpin models, raise `storageLimit`, or move Pods to other nodes. |

When the message ends with
`Only Pods that have not started use <models>: a Pod that needs models that do not fit together on one node never starts`,
a Pod is waiting for room for one of its models while it holds the others. It cannot start. Delete it,
raise `storageLimit` so that all its models fit on one node, or give it smaller models.

The model downloads as soon as room frees. The status of its caches shows `ModelDownloadPending` on that
node meanwhile. The scheduler does not see the room on a node's disk, so it may place a Pod on a full
node while others have room.

## Nothing is evicted from a full node

| Cause | Check | Fix |
| --- | --- | --- |
| The group's policy is `None` | `kubectl get localmodelnodegroups` shows the policy | Choose another policy. |
| Every model there is in use | `status.modelUsage` of the node's `LocalModelNode`: `pods` above zero. `Pending` Pods count. | Wait for Pods to stop, or delete Pods that cannot start. |
| The models are pinned | The caches have `local.cache.ai/pinned: "true"` | Unpin some. |
| The node agent does not report usage | `status.usageObservedTime` of the node's `LocalModelNode` is unset | Upgrade the agent, or fix what its log says it cannot read. |
| The node registered again a short while ago | `status.foundModels` lists the models | They are not evicted while the agent lists them. The agent stops once the controller takes them back. |

## Models are evicted and downloaded again and again

Each `Evicted` event names the model that needed the room:

```sh
kubectl get events -A --field-selector reason=Evicted,involvedObject.apiVersion=local.cache.ai/v1alpha1
```

The models that Pods use together on a node do not fit in its `storageLimit`, so each new Pod evicts a
model that the next one needs. Raise `storageLimit`, pin the models that must stay, or choose a policy
that keeps them, such as `LeastFrequentlyUsed`.

## A node holds more than `storageLimit`

This is expected when:

- `storageLimit` was lowered, or a `modelSize` raised, while Pods used the models or caches pinned
  them. The node evicts the rest once they are idle and unpinned.
- the node registered again, and a pinned model downloaded next to found models that Pods use. It fits
  again once those Pods stop.
- two pinned caches were created at the same moment and passed the webhook together. Unpin or delete
  one.

The real use of the disk can also exceed the limit when a `modelSize` is smaller than its model. Set
`modelSize` to what the model takes on the disk.

## The webhook refuses a cache

| Message | Means | Fix |
| --- | --- | --- |
| `LocalModelNodeGroup <group> cannot hold <uri> (<size>), which is larger than its storageLimit <limit>` | The model could never fit on a node. | Raise `storageLimit`, or use another group. |
| `the pinned models of LocalModelNodeGroup <group> go to every node and would need <total>, more than its storageLimit <limit>: <models>` | Pinned models must fit on each node together. | Unpin another model, or raise `storageLimit`. |
| `LocalModelNodeGroup <group> cannot hold <uri> (<size>) next to its pinned models, which take <pinned> of its storageLimit <limit> on every node: <models>` | The model would never have room next to the pinned ones. | Unpin a model, or raise `storageLimit`. |
| `LocalModelNodeGroup <group> has no room for the pinned model <uri> (<size>) on <nodes>, and its eviction policy is None` | With policy `None`, a pin needs room on every node now. | Delete caches on those nodes, raise `storageLimit`, or choose another policy. |
| `LocalModelCache <name> has the same StorageURI <uri>` | Two `LocalModelCache`s cannot share a source. | Use the existing cache: it can select more namespaces. |
| `<name> is that of LocalModelCache <cache>: use another name for this cache`, or `... of LocalModelNamespaceCache <namespace>/<cache>` | Claim and volume names join the cache, group and namespace names with dashes, so two caches would get the same one. | Rename the cache. |
| `PersistentVolumeClaim <namespace>/<claim> already exists and is being deleted: try again when it is gone` | A claim of that name is going away. | Wait for it, then try again. |
| `PersistentVolumeClaim <namespace>/<claim> already exists and belongs to LocalModelCache <cache>: mount that claim, or use another name for this cache` | A `LocalModelCache` of the same name already offers the claim there. | Mount that claim. |
| `PersistentVolumeClaim <namespace>/<claim> already exists and does not belong to this cache: delete it, or use another name for this cache` | Another claim has the name. | Delete it, or rename the cache. |
| `LocalModelCache <cache> is in use: Pod <namespace>/<pod> mounts PersistentVolumeClaim <claim>. Delete the workload first`, or the same for a `LocalModelNamespaceCache` | The delete or change would remove a claim that a Pod mounts. | Stop the workload first. |
| `NodeGroup <group> not found` | A `LocalModelNamespaceCache` names a group that does not exist. | Create the group first, or fix the name. |
| `storage.parameters are part of the model's source and cannot change: delete and recreate the cache` | They name the model's folder. | Create another cache. |
| `StorageUri is immutable`, `pvcRef is immutable` or `storage mode is immutable` | These cannot change. | Create another cache. |
| `modelSize <size> must not be negative` | A negative size would make room for other models. | Set the size the model takes on the disk. |
| `namespaceSelector is invalid` | The selector cannot be parsed. | Fix it. |
| `nodeGroups and pvcRef are mutually exclusive`, or `one of nodeGroups or pvcRef must be set` | A `LocalModelNamespaceCache` keeps its model on nodes or on a shared PVC. | Set exactly one. |
| `destination pvc "<claim>" already holds model "<uri>" via cache <namespace>/<cache>` | Another cache imports the same source into that claim. | Mount that cache's claim. |
| `failed calling webhook "localmodelcache-validator.webhook.local.cache.ai"` or `"localmodelnamespacecache-validator..."` | The controller, which serves the webhooks, is down or starting, or cert-manager has not issued its certificate. | Check `kubectl get pods -n localmodelcache` and cert-manager, then try again. |

## The webhook warns about a cache

A warning does not stop the write. `kubectl` prints it.

| Warning | Means |
| --- | --- |
| `LocalModelNodeGroup <group>: its pinned models take <pinned> of its storageLimit <limit> on every node, so these models no longer fit on any node, and the Pods that need them wait: <models>` | After this pin, the models named cannot get room next to the pinned ones anywhere. Their Pods wait. |
| `LocalModelNodeGroup <group>: the pinned model <uri> evicts idle models to make room on <nodes> (policy <policy>)` | The pin removes idle models from those nodes. |
| `LocalModelNodeGroup <group>: the pinned model <uri> waits for room on <nodes>, where Pods use or caches pin the other models` | The pinned model downloads there only once room frees. |

## A cache cannot be deleted, or stays `Terminating`

- **Refused with `is in use`:** a Pod that has not finished mounts its claim. `Pending` and
  terminating Pods count. Stop the workload, wait for its Pods to go, and delete again.
- **Stays `Terminating`:** the controller removes the cache's finalizer once it has cleaned up. Check
  that the controller runs, and read its log. Remove the finalizer by hand only when you uninstall
  without the controller: the claims, volumes and files then stay.

## A claim is missing, or stays `Terminating`

| Sign | Cause | Fix |
| --- | --- | --- |
| A namespace has no claim of a `LocalModelCache` | The namespace does not match `namespaceSelector`, by default the label `local.cache.ai/models: enabled`. | `kubectl label namespace <namespace> local.cache.ai/models=enabled`. |
| `status.persistentVolumeClaims` leaves out a claim, and the controller logs an error about its volume | A PersistentVolume with the claim's volume name exposes another path, for example one created by a version that used `subPath`. | Delete and recreate the cache, and remove `subPath` from its workloads. |
| Claims stay `Terminating` | Their namespace left the cache's selector while Pods mounted them. | Stop those Pods. After you restore the label, scale the Deployments there to zero and back. |
| A volume stays `Terminating` and the status leaves its claim out | You deleted the volume, or created a claim of the cache yourself and its namespace then left the selector: the volume waits for its claim. | Stop the Pods that mount the claim and delete it. The controller creates both again. |

## A node has no node agent

```sh
kubectl get daemonset localmodelcache-node-agent -n localmodelcache
kubectl describe daemonset localmodelcache-node-agent -n localmodelcache
```

| Cause | Fix |
| --- | --- |
| No node group selects the node | Compare the node's labels with the `nodeAffinity` of your `LocalModelNodeGroup`s: `kubectl get localmodelnodegroup <group> -o jsonpath='{.spec.persistentVolumeSpec.nodeAffinity}'`. If they match, look for an `InvalidNodeAffinity` event in `kubectl describe localmodelnodegroup <group>`. |
| The node has taints that the agent does not tolerate | Add them to the `tolerations` of the node group, or to `localmodelcache.localmodelnode.controller.tolerations` in the chart for all groups. They apply to the download Jobs too. If they are there, look for an `InvalidTolerations` event on the node group, or on the DaemonSet for those of the chart. |
| The controller does not run, so nothing places the agents | Read the log of the Deployment `localmodelcache-controller-manager`. |
| On OpenShift, the agent's Pod is refused by the SecurityContextConstraints | Install with `openshift.enabled=true`. |
| The agent runs but does nothing, and logs `localModel.jobNamespace changed` | The setting changed while it ran. Restart the agents: `kubectl rollout restart daemonset/localmodelcache-node-agent -n localmodelcache`. |

## Permission denied on the host path

The node agent and the downloads run as UID and GID 1000.

- **Outside OpenShift:** give them the host path on each node:
  `mkdir -p /mnt/models/models && chown 1000:1000 /mnt/models /mnt/models/models`.
- **On OpenShift:** keep the path under `/var`, such as `/var/mnt/models`, with `openshift.enabled=true`.
  The chart prepares it, with the SELinux label containers need, when the node agent's Pod starts. After
  you mount a new disk there, delete that Pod.
- **A custom download container that sets another `runAsUser`** writes files that the agent cannot
  delete. Remove its `runAsUser`, and give the files to UID 1000:
  `chown -R 1000:1000 /mnt/models/models /mnt/models/.partial`.
- **The job namespace enforces the `restricted` Pod Security Standard:** the download Pods are refused.
  Relax it for `localmodelcache-jobs`.

## Files stay on a node

| Cause | Fix |
| --- | --- |
| Another cache of the same source still exists | Expected: caches of one source share the folder, which goes with the last of them. |
| A Pod on the node still mounts the folder, through a volume of your own | It goes once the Pod stops. |
| The node registered again, and the folder is not of a cache of its groups | It goes ten minutes after the agent found it, once no Pod uses it. |
| The node left its group, and the caches still name the group | It goes when the caches are deleted, or no longer name the group. |
| No node agent runs on the node | Remove the folder by hand. |
| A download container wrote it as another user, and the agent moved it to `<hostPath>/.partial/<storage key>.deleted` but cannot delete it | `chown -R 1000:1000` that folder, or remove it by hand. |
| `.partial` folders after a rollback to v0.4 | Remove them by hand. |

## A Deployment exceeds its progress deadline

While a large model downloads, the Deployment's Pods wait in `ContainerCreating`, and it may report
`ProgressDeadlineExceeded`. Its Pods keep waiting and start once the model is there. Raise
`progressDeadlineSeconds`, or pin the cache and wait until `copies.available` equals `copies.total`
before you deploy.

## A shared PVC cache is not `Ready`

A `LocalModelNamespaceCache` with `pvcRef` reports in its `Ready` condition:

```sh
kubectl get localmodelnamespacecache <cache> -n <namespace> -o jsonpath='{.status.conditions}'
```

| Reason | Means | Fix |
| --- | --- | --- |
| `PVCNotFound` | The claim does not exist in the cache's namespace. | Create it. |
| `PVCTerminating` | The claim is being deleted. It stays while Pods mount it, and no import runs onto it. | Create a cache for another claim, or recreate the claim once it is gone. |
| `UnsupportedAccessMode` | The claim is not `ReadWriteMany`. | Use a ReadWriteMany claim. |
| `UnsupportedVolumeMode` | The claim is not a filesystem. | Use `volumeMode: Filesystem`. |
| `InsufficientCapacity` | The claim is smaller than `modelSize`. | Use a larger claim. |
| `DestinationConflict` | Another cache already imports this source into the claim. | Use that cache. |
| `ImportPending` | The import Job has not started. | Check its Pod in the cache's namespace: quota, image, admission. |
| `ImportRunning` | The import runs. | Wait. |
| `ImportFailed` | The import Job failed. | Read the log of its Job, `<cache>-import`, fix the cause, and delete the Job to try again. |
| `ImportCredentialError` | The credentials of `serviceAccountName` or `storage` could not be found, so no Job was created. It is tried again. | Create them in the cache's namespace. |
| `ImportJobConflict` | Another Job has the name of the import Job. | Delete or rename that Job. |
| `ReimportBlocked` | The import Job is gone, and Pods still mount the claim, so no new import starts. | Stop those Pods. |
| `ImportSucceeded` | `Ready` is `True`. | |

## The kernel cache is not used

A Pod that cannot use or capture a kernel cache starts without it. Its warning goes to whoever created
the Pod, which for a Deployment is the ReplicaSet controller, so read the controller's log:

```sh
kubectl logs -n localmodelcache deployment/localmodelcache-controller-manager | grep -i 'kernel cache'
```

### Did this start use the cache?

The events of the Pod say it, about when its runtime becomes ready:

```sh
kubectl get events -n <namespace> --field-selector involvedObject.name=<pod>
```

| Event | Means |
| --- | --- |
| `KernelCacheUsed` | The runtime started with the cache. The message counts the compiled files that the cache holds, by library, and the new ones that the runtime added. |
| `KernelCacheIgnored` | The Pod loaded the cache, and its runtime compiled again. |
| `KernelCacheNotLoaded` | The Pod had caches, and none was for its GPU or CPU model. |
| `KernelCacheCaptured` | The Pod started without a cache, and captured what it compiled for the next ones. The message counts the compiled files by library. |
| `KernelCacheNotCaptured`, `KernelCacheCaptureFailed` | The Pod started without a cache, and its capture found nothing or failed. The message says why. |

A Pod without any of them has no kernel cache: look for a `KernelCacheSkipped` event on its
Deployment. The log of the init container `kernel-cache-linker` names the cache that it linked, as
long as the Pod exists:

```sh
kubectl logs <pod> -n <namespace> -c kernel-cache-linker
```

The runtime's own log shows it too. vLLM reports the kernels of Triton, TileLang and CuTeDSL in the
line `JIT kernel warmup finished in`. TileLang writes `TileLang begins to compile kernel` for each
kernel that it compiles, and nothing for those that it loads from the cache. When that time stays high
although the cache was used, see
[Kernels that no cache can hold](kernel-cache.md#kernels-that-no-cache-can-hold).

### vLLM stops with `BinaryExecutionEngine: Failed to add object file`

FlashAttention 4 found a broken file in its cache. vLLM 0.35 compiles the kernel again, but not for the
Inkling models, which have a FlashAttention of their own: there it stops, as earlier versions do for every
model. The container was most likely killed while it wrote the file, and the cache folder of a Pod
outlives its containers. The controller replaces the Pod after four crashes: see
[A Pod that the kernel cache keeps from starting](kernel-cache.md#a-pod-that-the-kernel-cache-keeps-from-starting).
To have it sooner, delete the Pod: the next one starts with a new folder. To leave
FlashAttention's cache out, set `FLASH_ATTENTION_CUTE_DSL_CACHE_ENABLED` to `0` in the runtime container.

### The capture finds nothing

A `KernelCacheCapture` that is `Unchanged` with `the runtime wrote nothing`, or `Failed` with
`NoKernels`, found no compiled kernels in the cache path of the runtime container, `/var/cache/vllm`
unless the container sets `VLLM_CACHE_ROOT` or [a `HOME` that the cache follows](kernel-cache.md#a-cache-in-home).
The webhook sets this path in the variables of the container. Look at what is in the folder now, and
which variables the processes really have:

```sh
kubectl exec <pod> -n <namespace> -c <container> -- sh -c 'ls -A "$VLLM_CACHE_ROOT"
  for p in /proc/[0-9]*; do
    tr "\0" " " <$p/cmdline | cut -c1-60
    tr "\0" "\n" <$p/environ | grep -E "^(VLLM_CACHE_ROOT|TRITON_CACHE_DIR|TILELANG_CACHE_DIR)="
  done 2>/dev/null'
```

| What you see | Cause | Fix |
| --- | --- | --- |
| The folder has kernels now, such as in `tilelang` or `triton` | The container was ready before the runtime compiled, so the capture was too early | Use a readiness probe that passes only then, such as vLLM's `/health` on its port. |
| The folder is empty, and vLLM's processes lack the variables or have others | A start script or an entrypoint replaces them | Keep the variables of the container in the script. |
| The folder is empty, and the container runs no vLLM | `local.cache.ai/kernelcache-container` names another container | Name the runtime container. |
| The folder has only files such as `modelinfos` | The runtime compiles nothing, or a library keeps its kernels elsewhere | Point the library's cache there: see [Add a cache](kernel-cache.md#add-a-cache). |

The next Pod of the revision captures again.

### Signs and causes

| Sign | Cause | Fix |
| --- | --- | --- |
| No kernel cache, no log | The Pod is not owned by a Deployment, lacks `local.cache.ai/kernelcache-supported: "true"`, or the controller was down when it was created | See [Opt in a Deployment](kernel-cache.md#opt-in-a-deployment). |
| `Kernel cache mount skipped` in the controller's log, or a `KernelCacheSkipped` event on the Deployment | The cache could not be mounted, for example because its registry does not answer, or a volume of the Pod overlaps its path | Fix what the log names. |
| `Kernel cache capture skipped` in the controller's log, or a `KernelCacheSkipped` event on the Deployment | The Pod cannot capture, for example because the runtime container has no readiness or startup probe | Fix what the log names. |
| The `KernelCacheCapture` is `Failed` with `NoKernels`, or `Unchanged` with `the runtime wrote nothing` | The capture found no compiled kernels in the cache path | See [The capture finds nothing](#the-capture-finds-nothing). |
| A `KernelCacheSkipped` event on the Deployment says that `no other Pod captures until it is deleted` | The capture of the revision failed in a way that its other Pods would repeat | See the two rows about `CacheTooLarge` and `CaptureRefused`. |
| The `KernelCacheCapture` is `Failed` with `CaptureFailed` | The registry did not take the image, or the capture container did not start in five minutes, for example because its image cannot be pulled, or ran out of the Pod's memory. The message says which | The next Pod of the revision captures again. To make one now, delete a Pod of the Deployment. |
| The `KernelCacheCapture` is `Failed` with `CacheTooLarge` | The runtime wrote more than `kernelcache.captureSizeLimit` into the cache path, such as a model that it downloads or converts there | Move the data out of the cache path, or raise the limit, then delete the `KernelCacheCapture`. The next Pod captures. |
| The `KernelCacheCapture` is `Failed` with `CaptureRefused` | A policy of the cluster refuses ephemeral containers. The message names it | Allow the controller's ServiceAccount, then delete the `KernelCacheCapture`. See [Capture](kernel-cache.md#capture). |
| The `KernelCacheCapture` is `Failed` with `ProducerEvicted` | The node evicted the Pod while it captured. The capture container copies the compiled files, which count against the Pod's `ephemeral-storage` limit | Raise the limit of the runtime container, then delete the `KernelCacheCapture`. The next Pod captures. |
| A `KernelCacheBlockedPod` event on the Deployment or LeaderWorkerSet | The Pod did not start with the kernel cache, so the controller replaced it by one without. The message says why | Fix what the message names. After ten minutes the next Pod uses the kernel cache again. If the runtime crashes without it too, the reason is another one: see the log of the Pod. |
| A `KernelCacheSkipped` event says `the kernel cache kept a Pod of this revision from starting` | The same, for the Pods that start in the ten minutes after it | Nothing, or delete the Pod after that time to have it use the cache. |
| A `KernelCacheCapture` gets a `CaptureNotUsed` event | The capture was not created by the controller for this revision | Delete it. The next Pod of the revision captures. |
| The `KernelCacheCapture` is `Complete`, and its `Ready` condition says `SignerUnavailable`, `SigningFailed` or `RegistryUnavailable` | The image is in the registry, but the controller could not sign it, for example because cert-manager has not issued the Secret `kernelcache-signer` | Fix what the message names. The controller tries again every minute. |
| A deleted `KernelCache` is not created again | The controller does not create it again from its capture | Nothing: the next Pod of the revision that loads no cache captures a new one. To stop using the kernel cache, remove the opt-in annotation. |
| After an upgrade, a workload starts once without its cache, and captures | The upgrade changed what the identity of a cache counts, and the cache of the revision no longer fits its Pods | Nothing. See [Upgrade](upgrade.md). |
| A `KernelCacheWarning` event says `pin the model with --revision <commit>` | vLLM serves a model ID in offline mode, and keys its kernels by the path of the current snapshot | Add `--revision <commit>`, or delete the `KernelCache` after a newer snapshot is downloaded. See [Opt in a Deployment](kernel-cache.md#opt-in-a-deployment). |
| A `KernelCacheWarning` event says that the container `sets HOME, but its cache path stays /var/cache/vllm` | The cache works, but not in the volume that the container has at `HOME`, or `HOME` is not a plain path. The message says why | Do what the message says, or set `VLLM_CACHE_ROOT: /var/cache/vllm` to keep it there without the event. See [A cache in HOME](kernel-cache.md#a-cache-in-home). |
| A `KernelCacheWarning` event says that the Pod's `imagePullSecrets leave out` a secret, or a Pod waits in `Init:ErrImagePull` with `authentication required` | The Pod has no login to the registry of its cache. A Pod that lists pull secrets gets none of its ServiceAccount's | Link the secrets to the ServiceAccount, and remove `imagePullSecrets` from the Pod template. See [Pull access of the workloads](kernel-cache.md#pull-access-of-the-workloads). |
| A Pod gets a Normal `KernelCacheNotLoaded` event, `no kernel cache for <GPU>` or `for the CPU <model>` | The caches that fit the Pod were made on other GPU or CPU models | Nothing: the Pod captures a cache for its GPU or CPU, and the next ones load it. See [GPU models](kernel-cache.md#gpu-models) and [CPU models](kernel-cache.md#cpu-models). |
| A Pod gets a Warning `KernelCacheNotLoaded` event | The Pod's GPU model is not known, for example because its node has several models, or on a node without an NVIDIA GPU, its CPU model | See [GPU models](kernel-cache.md#gpu-models) and [CPU models](kernel-cache.md#cpu-models). |
| A `KernelCacheNotLoaded` event says that the image of a cache `has no` folder | The cache image lacks the path that the `KernelCache` names | Delete the `KernelCache` to capture again. |
| A `KernelCacheCapture` gets an `AmbiguousNodeGroup` event | Its node is in several `KernelCacheNodeGroup`s | Set `local.cache.ai/kernelcache-nodegroup` on the Pod template. |
| A `KernelCacheCapture` gets a `NoMatchingNodeGroup` event | Its node is in no `KernelCacheNodeGroup` | Add the node to a group. |

The state of a `KernelCache` and its `Ready` condition tell whether the nodes can use it:

```sh
kubectl get kernelcaches -n <namespace>
kubectl describe kernelcache <cache> -n <namespace>
```

| State | Means |
| --- | --- |
| `Pending`, `Preparing` | Not all nodes have the cache yet. Pods load it as soon as one node has it. |
| `Ready` | All nodes have the cache. |
| `Degraded` | Some nodes have the cache, and others cannot get it. Pods that can land on one of the others start without it, and the rest load it. |
| `Error` | No node can get the cache, or the cache itself or its settings have a problem, such as a missing image. Pods start without a cache that they cannot load. |

The `REASON` column says why, and the message of the condition says more:

| Reason | Means |
| --- | --- |
| `FeatureDisabled` | The kernel cache is turned off in `localmodelcache-config`. |
| `NodeGroupNotFound` | Its `KernelCacheNodeGroup` does not exist, or it names none and there is no default. |
| `NoMatchingNodes`, `NoReadyNodes` | No node of the group exists, or none is ready. |
| `NoNodeWithGPUModel` | No ready node of the group has the GPU model of the cache. |
| `NoNodeWithCPUModel` | No ready node of the group without an NVIDIA GPU has the CPU model of the cache, or the cache names neither a GPU model nor a CPU model, as one captured before 0.7 or created without them. The message says what to do. |
| `ConfigError` | The `kernelcache` settings could not be read, or the mount type is not supported. |
| `VerificationFailed` | Its image has no signature that the configured CA and `subjectRegexp` accept. The message says why, and the controller checks again every ten minutes. See [Signatures](kernel-cache.md#signatures). |
| `RegistryUnavailable` | The controller could not read the image or its signature from the registry. The message says why, and the controller tries again every minute. |
| `VerifierUnavailable` | The CA that signatures are checked with, `kernelcache.artifactSecurity.cert.trustBundle`, could not be read. The controller tries again every minute. |
| `StorageError` | The controller could not start pulling its image onto the nodes, for example because the kernel cache job namespace is missing or a quota refuses the Jobs. The message says why, and the controller tries again every minute. |
| `WaitingForPreparation`, `Preparing` | The nodes are pulling its image. |
| `PreparationFailed` | Nodes could not pull its image. The message names them, and says why for the first. The state is `Degraded` when other nodes have the cache. |
| `ImageNotFound` | The registry no longer has its image, so Pods start without it. A deleted `KernelCache` that a backup or GitOps creates again reports it at once. The controller asks the registry every hour, when a Pod could load the cache, and every ten minutes once the image is missing, or every minute while it still has to check the signature. Delete the `KernelCache`, and the next Pod captures again. If the image is only sometimes missing, check that all replicas of the registry use the same storage. |
| `CacheReady` | The nodes can mount it. |

## A `KernelCache` stays `Terminating`, or its image stays in the registry

The controller deletes the image of a `KernelCache` that it captured before the `KernelCache` goes,
as `kernelcache.registry.imagePolicy: delete` asks. The same goes for a `KernelCacheCapture` that has no
`KernelCache`. Its events say what happened, and when the whole namespace is being deleted, which takes
no events, the controller's log:

```sh
kubectl get events -n <namespace> --field-selector involvedObject.name=<cache>
kubectl logs -n localmodelcache deployment/localmodelcache-controller-manager | grep 'delete the image'
```

| Sign | Cause | Fix |
| --- | --- | --- |
| `Terminating` for up to ten minutes, and `Cannot delete the image of a deleted KernelCache yet` in the controller's log | The registry cannot be reached, or fails | Wait. After ten minutes the `KernelCache` goes with `ImageDeletionFailed`. |
| `ImageDeletionFailed` with `UNSUPPORTED` or `405` | The registry does not allow deletes | Delete the image by hand, or allow deletes, such as `REGISTRY_STORAGE_DELETE_ENABLED=true` for Distribution. |
| `ImageDeletionFailed` with `401`, `403` or `forbidden` | The controller may not delete in the registry, or the image stream tags on OpenShift | Delete the image by hand, and grant the controller the right to delete. |
| `ImageDeletionFailed` with `get registry CA ConfigMap` | The ConfigMap of `registry.caConfigMapRef` is neither in the cache's namespace nor in the controller's. A namespace that is being deleted loses its own | Delete the image by hand, and create the ConfigMap in the controller's namespace. |
| `ImageDeletionFailed` with `outside configured endpoint` | The image is in another registry than `registry.endpoint` | Delete the image by hand. |
| `ImageRetained` | Another `KernelCache` uses the same image, or a capture that has no `KernelCache` yet | Nothing: the image goes with the last of them. If the last is a `KernelCache` that you created yourself, delete the image by hand. |
| `Terminating` for longer, with no event | The controller does not run | Start it. Remove the finalizer `local.cache.ai/kernelcache-image-finalizer` by hand only when you uninstall without the controller: the image then stays. |

## Report a problem

Include the version (`helm list -n localmodelcache`), the YAML of the cache, of the node group and of
the `LocalModelNode` of the node concerned, the events of the cache, and the logs of the controller,
of the node agent on that node and of the download Job. Remove credentials first.
