# Model cache

How to download models to nodes or to a shared PVC, and mount them. [Getting started](getting-started.md)
walks through it once, [Operations](operations.md) covers the tasks that follow,
[Edge cases](edge-cases.md) tells what happens in unusual cases, and
[Troubleshooting](troubleshooting.md) helps when something goes wrong.

## Define a node group

A node group is the nodes that its `nodeAffinity` selects, by any of their labels. The node agent
runs on each of them. Its PersistentVolume spec describes the local volume on each node, and its path
must match the node agent's host path (`localmodelcache.localmodelnode.controller.hostPath`). This one
takes the nodes that you label `local.cache.ai/node=worker`:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: LocalModelNodeGroup
metadata:
  name: gpu
spec:
  storageLimit: 200Gi
  persistentVolumeSpec:
    accessModes: [ReadWriteOnce]
    capacity:
      storage: 200Gi
    local:
      path: /mnt/models   # /var/mnt/models on OpenShift
    storageClassName: local-storage
    nodeAffinity:
      required:
        nodeSelectorTerms:
          - matchExpressions:
              - key: local.cache.ai/node
                operator: In
                values: [worker]
  persistentVolumeClaimSpec:
    accessModes: [ReadWriteOnce]
    resources:
      requests:
        storage: 200Gi
    storageClassName: local-storage
  tolerations:   # only if the nodes are tainted
    - key: nvidia.com/gpu
      operator: Exists
      effect: NoSchedule
```

The `tolerations` apply to the node agent and to the download Jobs. The tolerations of
`localmodelcache.localmodelnode.controller.tolerations` in the chart apply too, whatever the group.

When you add, change or delete a node group, the controller changes the node agent's DaemonSet, which
restarts the agents one by one. Downloads go on meanwhile.

`storageLimit` caps the models on each node of the group, counting each source once. Pinned models
go to every node, so a cache that would take them over the limit is refused, and so is a model too
large to fit next to them. Pinning a model that leaves another one too little room next to the
pinned models is allowed, with a warning that names the models that no longer fit on any node: Pods
that need them wait. Any other model takes room on a node only once a Pod there needs it (see
[Where models download](#where-models-download)). The check trusts `modelSize` and counts each
group on its own, so also give the models their own disk: PV and PVC sizes do not limit a `local`
volume. `kubectl get localmodelnodegroups` shows the limit and the space used on the fullest node.

With a disk of their own on every node, set `localmodelcache.localmodelnode.controller.requireMountedHostPath=true`.
A node that starts without the disk then downloads nothing, instead of filling its own disk. See
[Keep models off the node's own disk](operations.md#keep-models-off-the-nodes-own-disk).

## Where models download

Only pinned models go to every node of their groups, as soon as their cache is created. Pin a cache
with a label:

```sh
kubectl label localmodelnamespacecache qwen3 -n inference local.cache.ai/pinned=true
```

Any other model downloads to a node once a Pod that mounts its claim is scheduled there. The node
agent sees the Pod, the controller adds the model to that node, and the Pod waits in
`ContainerCreating` until the download ends (see [Wait for the download](#wait-for-the-download)).
The model then stays on the node for the next Pods, until the node evicts it to make room or its
cache is deleted. A node that joins the group gets the pinned models only, and removing the label
leaves the model where it is.

A cache's `status.nodeStatus` shows `ModelOnDemand` for the nodes that do not have its model because
no Pod there needed it, and `status.copies.total` leaves them out.

A node that registers again, for example after it was removed from the cluster and joined back,
keeps its models. Its node agent lists the complete models it finds on the disk in the
`status.foundModels` of the node's new LocalModelNode, and the controller takes back those of the
caches of the node's groups, which count toward `storageLimit` again. The agent deletes the folders
of other models ten minutes after it found them. A pinned model that the node lacks may download
before its agent reports: if Pods on the node already use the models it found, the node then holds
more than `storageLimit` until they stop.

### Make room on a full node

A node that has no room for a model that a Pod there needs, or for a pinned model, evicts models
that no Pod on it uses and no cache pins, in the order of the group's eviction policy:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: LocalModelNodeGroup
metadata:
  name: gpu
spec:
  storageLimit: 200Gi
  eviction:
    policy: LeastRecentlyUsed   # the default
  persistentVolumeSpec: ...
```

| `policy` | Evicts first |
| --- | --- |
| `LeastRecentlyUsed` (default) | The model whose last Pod on the node stopped longest ago. A model that no Pod on the node used counts from the creation of its newest cache. |
| `LeastFrequentlyUsed` | The model that Pods on the node started to use the fewest times. |
| `OldestFirst` | The model whose newest cache was created first. |
| `LargestFirst` | The largest model, so that the fewest models go. |
| `None` | Nothing: a model stays on a node until its cache is deleted, so on a full node new Pods wait. |

The other policies break ties by recency. A model is in use on a node while a Pod there that has
not finished, a `Pending` one included, mounts a claim of it: the claims the controller creates, or
a PersistentVolume of your own of the model's folder. Each node counts its own uses and evicts only
from itself. Only the models needed go: when the policy takes a small model and then a large one
that makes enough room alone, the small one stays.

When evicting would not make room, because the other models on the node are in use or pinned, the
model waits. Its caches get a `WaitingForSpace` event that names the node and the models in the way,
`status.nodeStatus` shows `ModelDownloadPending` there, and the download starts as soon as room
frees. A Pod that mounts several models holds those already on its node while it waits for the
others, so a Pod whose models do not fit on one node together never starts: the event says so when
only Pods that have not started use the models in the way. The scheduler does not see the room on a
node's disk either, and may place a Pod on a node whose models are all in use, where it waits. Size
`storageLimit` for the models that run together on a node. An evicted model's caches get an
`Evicted` event, and the model downloads to that node again when a Pod there needs it. The node
group's status shows the space each node uses:

```yaml
status:
  used: 180Gi          # on the fullest node
  available: 20Gi      # room left on every node
  nodes:
    - name: worker-1
      used: 180Gi
    - name: worker-2
      used: 156Gi
```

Lowering `storageLimit`, or a cache growing its `modelSize`, evicts idle models until each node fits.
Models in use or pinned beyond the limit stay. The node agent reports which models Pods use, so a
node evicts nothing while its agent does not report, as during an upgrade from v0.4, or while it
cannot read the claim of a Pod on the node. The agent then logs the error and deletes no model folder
until it can. Eviction cannot
see Pods that mount a volume of the whole node path, rather than of a model's folder, and a Pod that
is scheduled at the moment its model is evicted waits until the model downloads again.

## Cache the model and mount it

Cache the model in the namespace your workload runs in:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: LocalModelNamespaceCache
metadata:
  name: qwen3
  namespace: inference
spec:
  sourceModelUri: hf://Qwen/Qwen3-0.6B
  modelSize: 2Gi
  nodeGroups: [gpu]
```

The controller creates the PVC `qwen3-gpu` in `inference`, which `status.persistentVolumeClaims`
lists. The model downloads to a node of the group once a Pod that mounts the claim runs there, or to
every node at once if the cache is pinned. The root of the claim is the model's own folder, so mount
it at any directory without a `subPath`:

```yaml
spec:
  containers:
    - name: vllm
      image: vllm/vllm-openai:latest
      args: ["--model", "/models/qwen3"]
      volumeMounts:
        - name: model
          mountPath: /models/qwen3
          readOnly: true
  volumes:
    - name: model
      persistentVolumeClaim:
        claimName: qwen3-gpu
        readOnly: true   # the Pod cannot change the model
```

## Wait for the download

The volume is pinned to the node group, so the Pod runs on one of its nodes. A download writes to a
staging folder that becomes the model's folder only once it finishes, so on a node without the model
the Pod waits in `ContainerCreating`, with `FailedMount` events, until the download ends. The kubelet
then mounts the model on its next try, at most about two minutes later. If the download fails, the
node agent records a `ModelDownloadError` Warning event on the Pod that says why and names the
download Job; the Pod keeps waiting until a later download succeeds. A Deployment may report that
it exceeded its `progressDeadlineSeconds` while a large model downloads, but its Pods keep waiting;
raise the deadline to avoid the noise. A download Pod that writes nothing to the model's folder for
15 minutes hangs: the node agent restarts it, and its Job tries again in the same folder
(`localmodelcache.localmodel.agent.downloadStallTimeoutSeconds`). To have a model on every node before you deploy, pin its
cache and wait until `status.copies.available` equals `status.copies.total`.

## How claims behave

The node group's volume must be `local` or `hostPath`. The volume behind the claim is always
`hostPath`: Kubernetes would change the group and the SELinux labels of a `local` volume for the
first Pod that mounts it, and lock out the others.

A claim always exposes the model it was created for. If a PersistentVolume of the same name
exposes another path, for example one created by a version that used `subPath`, the controller
logs an error and leaves the claim out of the status. Delete and recreate that cache, and remove
`subPath` from its workloads.

With `disableVolumeManagement` the controller creates no claims, and `status.subPath` gives the
model's path inside the node group's volume.

## Delete a cache

Deleting the cache, or removing a node group from it, is refused while a running Pod mounts the
claim. A node that leaves the group, for example because it lost its label, is no longer counted
but keeps its files until the cache is deleted. The whole example is in
[docs/samples/vllm-node-local.yaml](samples/vllm-node-local.yaml).

## Share a model between namespaces

`LocalModelCache` is cluster-scoped. The controller creates the PVC `<cache>-<node group>` in every
namespace that `namespaceSelector` selects, also in namespaces created or labelled later:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: LocalModelCache
metadata:
  name: qwen3
spec:
  sourceModelUri: hf://Qwen/Qwen3-0.6B
  modelSize: 2Gi
  nodeGroups: [gpu]
  # namespaceSelector:          # the default
  #   matchLabels:
  #     local.cache.ai/models: enabled
```

```sh
kubectl label namespace team-a team-b local.cache.ai/models=enabled
kubectl get localmodelcache qwen3 -o jsonpath='{.status.persistentVolumeClaims}'
# ["team-a/qwen3-gpu","team-b/qwen3-gpu"]
```

Mount `qwen3-gpu` as above: at any directory, without a `subPath` and with `readOnly: true`. The
namespaces share one copy of the model on each node. The whole example is in
[docs/samples/vllm-cluster-cache.yaml](samples/vllm-cluster-cache.yaml).

| `namespaceSelector` | Namespaces |
| --- | --- |
| left out | those labelled `local.cache.ai/models: enabled`, for every such cache |
| `matchExpressions: [{key: kubernetes.io/metadata.name, operator: In, values: [team-a, team-b]}]` | a fixed list |
| `matchExpressions: [{key: kubernetes.io/metadata.name, operator: DoesNotExist}]` | none: only download |
| `{}` | all, including those of the system |

Whoever may label namespaces decides who can read the models. The job namespace never gets a claim
for workloads.

Deleting the cache, or a change of its selector or node groups, is refused while a running Pod
mounts a claim that it would delete. Nothing refuses to remove the label of a namespace: its claims
stay in `Terminating` until the Pods that mount them finish, and new Pods there cannot use them.
Running Pods keep the files, since the cache still exists. A rolling update there waits for a Pod that
cannot start, so after you restore the label, scale the Deployment to zero and back.

If you delete a volume, or create a claim of the cache yourself and its namespace loses the label, the
volume can wait in `Terminating` for its claim and the status leaves the claim out. Stop the Pods and
delete the claim: the controller creates both again.

### `LocalModelCache` or `LocalModelNamespaceCache`

| | `LocalModelCache` | `LocalModelNamespaceCache` |
| --- | --- | --- |
| Scope | cluster | namespace |
| PVCs for workloads | in the selected namespaces | in its own namespace |
| Shared PVC (`pvcRef`) | no | yes |

Caches with the same source, which is `sourceModelUri` and `storage.parameters`, share one folder on
each node. The files stay until the last of them is deleted.

A claim belongs to the cache that created it. A `LocalModelNamespaceCache` is refused while a claim
it would create exists, either one of a `LocalModelCache` or your own. A `LocalModelCache` is
accepted, leaves such claims alone and creates its own when the name is free. So do not reuse the
name of a `LocalModelCache` for a `LocalModelNamespaceCache`.

### Move from `LocalModelNamespaceCache`

Claims of caches with the same name and node group have the same name, so the `LocalModelCache`
creates its claim when the other is gone. The files stay all the time.

1. Create the `LocalModelCache` with the same name and source, and label the namespaces.
2. In one namespace at a time, stop the workload and delete the `LocalModelNamespaceCache`.
3. Wait until the status of the `LocalModelCache` lists the claim, then start the workload.

### Your own volumes

With `disableVolumeManagement`, or for a claim of another name, create a `hostPath` PV and a PVC
yourself. The path is the node group's path followed by `status.subPath`. Give the PV the node
affinity of the node group, `type: Directory` and a `claimRef` to your claim, and mount the claim
with `readOnly: true`. A Pod that mounts it brings the model to its node like one that mounts the
controller's claim. Deleting the last cache of the model is not refused for such a claim, but the
node agent keeps the files on a node until the Pods there that mount them stop.

## Shared PVC instead of node disks

To keep one copy on network storage, create a ReadWriteMany PVC and point the cache at it
with `pvcRef` instead of `nodeGroups`. The controller imports the model into `models/<storage
key>` on the claim with a Job in the same namespace, and `status.subPath` reports that path. The
data is yours: deleting the cache is allowed at any time and leaves the files on the PVC.
See [docs/samples/vllm-shared-pvc.yaml](samples/vllm-shared-pvc.yaml).

## Credentials and internal sources

For a private source, put the credentials in a Secret, list it under `secrets` of a ServiceAccount, and
name that ServiceAccount in the cache's `spec.serviceAccountName`. `oci://` sources use
`spec.imagePullSecrets` instead. They belong in the namespace that
runs the download: `localmodelcache-jobs`, or the namespace of the cache when it uses `pvcRef`.

For S3, the Secret holds `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`. Annotate it with
`local.cache.ai/s3-endpoint` and the other `local.cache.ai/s3-*` settings if the storage is not AWS.
A cache can set some of them for itself, over those of the Secret, in `spec.storage.parameters`:
`endpoint_url` (with its scheme), `region`, `verify_ssl` and `anonymous`, each as a string.

For a private CA, set the Helm value `localmodelcache.storage.caBundleConfigMapName`, and create that
ConfigMap with the key `cabundle.crt` in the same namespaces. Downloads then trust it next to the public
CAs. If the ConfigMap is missing, the download Pod waits in `ContainerCreating`.

Downloads of `https://` and `http://` sources, such as archives, git repositories and Azure storage,
refuse a host with a private name or address. Otherwise anyone who may create a cache could read from
the internal services of the cluster. Allow your own hosts, and those that they redirect to:

```yaml
localmodelcache:
  storage:
    allowedPrivateHosts:
      - git.corp.example
      - "*.blob.core.windows.net"      # every name below the domain, for Azure private endpoints
```

`"*"` allows every host. Loopback and link-local addresses and the metadata services of clouds stay
refused. Other sources, such as `s3://`, `hf://` and `oci://`, have no such check.

## Custom download container

Download Jobs run the `localmodelcache-storage-initializer` image built from `python/storage`. To use another
image for some URIs, for example one from an internal registry, create a
`ClusterStorageContainer` with `workloadType: localModelDownloadJob`. See
[docs/samples/storage-container.yaml](samples/storage-container.yaml).

Each entry of `supportedUriFormats` matches by `prefix` or by `regex`, and can also set how the
download runs for the URIs it matches. This lets you name a storage, such as an internal S3 service,
with a prefix of your own:

```yaml
apiVersion: local.cache.ai/v1alpha1
kind: ClusterStorageContainer
metadata:
  name: internal-s3
spec:
  workloadType: localModelDownloadJob
  container:
    name: storage-initializer          # no image: the configured download image
  supportedUriFormats:
    - prefix: s5-cmd://
      targetPrefix: s3://              # the container receives s3://bucket/model
      serviceAccountName: s5-reader    # credentials, when the cache names none
      env:
        - name: AWS_ENDPOINT_URL
          value: https://s5.internal:9000
```

A cache with `sourceModelUri: s5-cmd://bucket/model` is then downloaded from `s3://bucket/model`.

| Field | Effect |
| --- | --- |
| `targetPrefix` | Replaces `prefix` in the URI the container receives. Only with `prefix`. |
| `env` | Added to the download container. It replaces variables of the same name from `container` and from credentials. |
| `serviceAccountName` | Its Secrets give the credentials, as with a cache's `spec.serviceAccountName`, which comes first, as does `spec.storage.key`. It is read in the namespace of the download (see [Credentials](#credentials-and-internal-sources)). The download Pod does not run as it. |
| `container.image` left out | The configured download image, and its resources if `container` sets none. |

Which variables a container reads depends on it. The download image reads `AWS_ENDPOINT_URL`, while
s5cmd reads `S3_ENDPOINT_URL` and ignores `AWS_ENDPOINT_URL`. Credentials give `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY`, but the `local.cache.ai/s3-endpoint` annotation and
`localmodelcache.storage.s3.endpoint` set only `AWS_ENDPOINT_URL` and `S3_ENDPOINT`, so set the
endpoint of such a container in `env`.

The first matching entry is used, from the `ClusterStorageContainer`s in order of name.
`workloadType` is `localModelDownloadJob` by default. The API refuses a `regex` that is not valid; the
node agent skips and logs one from before that check.

Download Pods on the nodes run as the node agent's user, UID 1000, whatever user their image names,
so that the node agent can delete what they download. Do not set another `runAsUser` in `container`.
Shared-PVC imports run as their namespace allows.

A model's folder is keyed by the URI that the cache names, so `s5-cmd://bucket/model` and
`s3://bucket/model` are two copies, and changing a `ClusterStorageContainer` never moves a model.
Creating, changing or deleting one restarts the downloads of the URIs it matches that failed or have
not started yet. A download that runs on a node finishes with its old settings, and a shared-PVC
import that runs restarts. Finished downloads are kept.

## Teams that share a cluster

Node-local caches do not separate teams. A cache exposes the folder of its source, even if another
cache downloaded the model with credentials that this one lacks. Download Jobs run in one namespace,
and any cache can name the credentials there. A `ClusterStorageContainer` that names a
`serviceAccountName` gives its credentials to every cache whose URI it matches, in any namespace. Use
shared PVCs, whose import runs in the namespace of the cache, or let RBAC decide who creates
node-local caches.

Caches whose `storage.parameters` differ, such as `endpoint_url`, never share a folder, so one cannot
replace the model of another. The parameters of a cache cannot change.
