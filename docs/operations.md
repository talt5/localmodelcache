# Operations

The tasks of running LocalModelCache day to day. [Model cache](model-cache.md) explains the concepts
they rely on, and [Edge cases](edge-cases.md) what happens around them.

## See what is where

Each node group shows its limit, the space its models take on its fullest node, and its eviction
policy. Its status lists every node:

```sh
kubectl get localmodelnodegroups
kubectl get localmodelnodegroup gpu -o jsonpath='{range .status.nodes[*]}{.name}{"\t"}{.used}{"\n"}{end}'
```

Each cache shows the state of its model on every node of its groups, and counts its copies:

```sh
kubectl get localmodelnamespacecache qwen3 -n inference -o jsonpath='{.status.nodeStatus}'
kubectl get localmodelcache qwen3 -o jsonpath='{.status.copies}'
```

The controller keeps a `LocalModelNode` for each node of a group, named after the node. It tells
what the node holds and how Pods there use it:

```sh
kubectl get localmodelnode worker-1 -o yaml
```

| Field | Tells |
| --- | --- |
| `spec.localModels` | The caches whose models the node holds or downloads. The controller writes it. |
| `status.modelStatus` | The download state of each of them, by `<cache>` or `<namespace>/<cache>`. |
| `status.modelUsage` | For each model folder, by storage key: the `pods` on the node that mount it, the `pendingPods` among them that have not started, `lastUsedTime` and `useCount`. |
| `status.usageObservedTime` | Set while the node agent reports usage. While it is unset, nothing is evicted from the node. |
| `status.foundModels` | Complete model folders on the disk that the spec does not list: those found when the node registered again, and those that Pods still use. |
| `status.conditions` | `ModelDiskMounted`, with `requireMountedHostPath`: whether the disk of the models is mounted. |

The node agent writes the status. A model's folder on the node is `<hostPath>/models/<storage key>`.
For a cache without `storage.parameters`, the storage key is the first 16 hex digits of the SHA-256
of its `sourceModelUri`:

```sh
printf '%s' 'hf://Qwen/Qwen3-0.6B' | sha256sum | cut -c1-16
```

## Load a model before Pods need it

Pin the cache to download its model to every node of its groups, then wait until
`copies.available` equals `copies.total`:

```sh
kubectl label localmodelnamespacecache qwen3 -n inference local.cache.ai/pinned=true
kubectl get localmodelnamespacecache qwen3 -n inference -o jsonpath='{.status.copies}'
```

The pinned models of a group must fit on each node together, so the webhook refuses a pin that would
exceed `storageLimit`. It warns when a pin evicts models, waits for room on some nodes, or leaves
another model too little room on every node. A pinned model is never evicted. When it no longer has
to be everywhere, remove the label: the nodes keep the model, which can then be evicted.

```sh
kubectl label localmodelnamespacecache qwen3 -n inference local.cache.ai/pinned-
```

To load a model on chosen nodes only, run a Pod there that mounts the claim. It waits in
`ContainerCreating` while the model downloads, then ends, and the model stays on the node until it
is evicted:

```yaml
apiVersion: batch/v1
kind: Job
metadata:
  name: load-qwen3-worker-2
  namespace: inference
spec:
  ttlSecondsAfterFinished: 600
  template:
    spec:
      restartPolicy: Never
      nodeSelector:
        kubernetes.io/hostname: worker-2   # the node's hostname label
      containers:
        - name: load
          image: busybox:1.36
          command: ["true"]
          volumeMounts:
            - name: model
              mountPath: /model
              readOnly: true
      volumes:
        - name: model
          persistentVolumeClaim:
            claimName: qwen3-gpu
            readOnly: true
```

## Add a node

1. Outside OpenShift, create the host path on the node and give it to UID and GID 1000, as in
   [Install](install.md#requirements).
2. Label it so that it matches the `nodeAffinity` of the group:

   ```sh
   kubectl label node worker-4 local.cache.ai/node=worker
   ```

The node agent starts there, the controller creates the node's `LocalModelNode`, and the node
downloads the pinned models of its groups. The other models come when Pods there need them.

If the node has a taint, the group needs a matching entry in its `tolerations`. Without one the node
gets no agent: nothing downloads there, and Pods that need a model on it wait.

## Take a node out

| To | Do | The models |
| --- | --- | --- |
| Maintain it | `kubectl drain <node> --ignore-daemonsets` | Stay on its disk. While it is `NotReady`, caches show `NodeNotReady` for it, except the models it holds, which stay `ModelDownloaded`. |
| Remove it from the group | Remove the labels that its group selects | It is no longer listed in the caches' status, and keeps the models it holds for the group until their caches are deleted or no longer name the group. The node agent stays there until then, deletes them, and leaves. To free the disk sooner, stop the Pods there that use the models and remove `<hostPath>/models` on it by hand: the agent then leaves within about a minute. |
| Remove it from the cluster | `kubectl delete node <node>` | The controller deletes its `LocalModelNode` and its download Jobs. The files stay on the disk. |

A node that registers again with the same name and its disk keeps its models. Its node agent reports
the complete folders it finds in `status.foundModels`, and the controller takes back those of the
caches of the node's groups. The agent deletes the folders of other models ten minutes after it found
them, once no Pod uses them. A pinned model that the node lacks may start to download before the agent
reports: if Pods on the node already use found models, the node then holds more than `storageLimit`
until they stop.

## Change the room on the nodes

```sh
kubectl patch localmodelnodegroup gpu --type=merge -p '{"spec":{"storageLimit":"300Gi"}}'
```

| Change | Effect |
| --- | --- |
| Raise `storageLimit` | The models that waited for room download. |
| Lower `storageLimit` | Each node evicts idle models that no cache pins until it fits. Models in use or pinned stay, even beyond the limit, and the group shows `available: 0`. |
| Raise a cache's `modelSize` | The same, on the nodes that hold the model. The webhook refuses a size that could never fit. |
| Lower a cache's `modelSize` | Frees room in the count. Nothing is deleted. |
| Change `eviction.policy` | The next eviction follows the new order. `None` stops evictions. |

`storageLimit` trusts `modelSize`, and the PV and PVC sizes of the group do not limit a `local` or
`hostPath` volume. Give the models a disk of their own, at least as large as the limit, and set
`modelSize` to the size the model takes on the disk.

## Keep models off the node's own disk

A node whose model disk is not mounted, for example after a reboot, still has the folder that the disk
goes on, and models would download into it until the node is under disk pressure. Once every node of
your node groups has a disk mounted for the models, require it:

```yaml
localmodelcache:
  localmodelnode:
    controller:
      hostPath: /var/mnt/models
      requireMountedHostPath: true
```

The node agent then checks where the `hostPath` is, and every download Pod checks it again before it
writes. Either the `hostPath` or a folder above it must be the mount point of a disk, a partition or a
logical volume. These count as the node's own disk:

- what is mounted at `/` or `/var`;
- the one that holds the kubelet's folder, `/var/lib/kubelet`, also when it is mounted somewhere else.

Write the `hostPath` without symbolic links, or the check may take a disk for the node's own. The value is
`false` by default, since a node with a single disk keeps its models there.

While the disk is missing on a node:

- nothing is downloaded, moved or deleted in the folder, and the node's download Jobs are deleted;
- its models count as they did before, and none is evicted. Caches show `ModelDiskNotMounted` there;
- Pods that need a model on it wait, with a `ModelDiskNotMounted` Warning event;
- the condition `ModelDiskMounted` of its `LocalModelNode` is `False`, and says what the folder is on.

```sh
kubectl get localmodelnodes -o custom-columns='NODE:.metadata.name,DISK:.status.conditions[?(@.type=="ModelDiskMounted")].status,MESSAGE:.status.conditions[?(@.type=="ModelDiskMounted")].message'
```

Mount the disk, and the node goes on with the models on it. The agent sees a disk at the `hostPath`
itself within a minute. A container does not see a disk that is mounted above its folder, or in place of
one that was there when it started, so the agent also restarts every ten minutes while the disk is
missing. To not wait for that, delete its Pod. Do so for a new, empty disk on OpenShift too, so that the
chart prepares it.

### Clear models off the node's own disk

Models that are already on the node's own disk keep their space, and the disk that is mounted over them
hides them. Remove them before you mount it:

1. Cordon the node and delete the Pods there that use models.
2. With `requireMountedHostPath: true`, wait until the node shows `ModelDiskNotMounted`, and no download
   Pod runs there. Without it, remove the label that its node group selects.
3. On the node, check that no disk is mounted, then delete what is in the folder:

   ```sh
   findmnt --target /var/mnt/models   # must show the node's own disk
   rm -rf /var/mnt/models/models /var/mnt/models/.partial
   ```

4. Mount the disk, put the label back if you removed it, and uncordon the node.

## Retry a failed download

The model shows `ModelDownloadError` on a node from the first failure of its download, while the Job
retries its Pod a few times. Once the Job has failed for good, the node agent does not try again while
the Job exists. Finished Jobs expire after `jobTTLSecondsAfterFinished`, one hour by default.

1. Find the Job, and read why it failed:

   ```sh
   kubectl get jobs -n localmodelcache-jobs -l model=qwen3,node=worker-1
   kubectl logs -n localmodelcache-jobs job/<job name>
   ```

   For a `LocalModelNamespaceCache`, add `modelNamespace=<namespace>` to the selector.
2. Fix the cause: the URI, the credentials, the CA bundle or the `ClusterStorageContainer`. See
   [A model shows ModelDownloadError](troubleshooting.md#a-model-shows-modeldownloaderror).
3. Delete the failed Job. The node agent starts a new one:

   ```sh
   kubectl delete job -n localmodelcache-jobs <job name>
   ```

Creating, changing or deleting a `ClusterStorageContainer` restarts by itself the downloads of the URIs
it matches that failed or have not started.

## Rotate credentials

Update the Secret, or the ServiceAccount that lists it, in the namespace of the downloads:
`localmodelcache-jobs`, or the namespace of a cache that uses `pvcRef`. Downloads that start later use
the new credentials. Finished downloads are kept, and nothing downloads again.

## Move to a new version of a model

`sourceModelUri` and `storage.parameters` cannot change: they name the model's folder. Create a cache
for the new source, move the workloads to its claim, then delete the old cache once no Pod mounts its
claim. While both exist, a node that holds both counts both. If the old cache is pinned, pin the new
one only once the group has room for both on every node, or the webhook refuses the pin.

## Clean up the disks

The node agent deletes the folder of a model on its node once no cache lists it there, except while a
Pod on the node uses it. It also removes the downloads that no Job will finish. It cannot remove:

- the files of a node where it no longer runs;
- files that a download container wrote as another user than UID 1000;
- the `.partial` folders that remain after a rollback to v0.4.

Remove those by hand on the node. Remove a model's folder by hand only when no cache of its source is
left, or the node agent downloads it again.

## Uninstall

1. Stop the workloads that mount caches or opt into the kernel cache.
2. With the controller still running, delete the caches, kernel caches, their captures and the node
   groups, so that the controller removes their claims, volumes, images and finalizers, and the node
   agents delete the files:

   ```sh
   kubectl delete localmodelnamespacecaches --all -A
   kubectl delete localmodelcaches --all
   kubectl delete kernelcaches,kernelcachecaptures --all -A
   kubectl delete localmodelnodegroups,kernelcachenodegroups --all
   ```

3. Uninstall the charts, the CRDs last:

   ```sh
   helm uninstall localmodelcache -n localmodelcache
   helm uninstall localmodelcache-crd -n localmodelcache
   ```

4. The job namespaces, `localmodelcache-jobs` and `localmodelcache-kernelcache-jobs`, stay with your
   Secrets. Delete them when you no longer need those.

Uninstalling the CRD chart deletes every object of its kinds. Objects that still have a finalizer when
the controller is gone keep their CRD in deletion until you remove the finalizer.

## Watch for trouble

| Watch | Means |
| --- | --- |
| `status.copies.failed` above zero on a cache | A download failed on a node. |
| `WaitingForSpace` events | A model waits for room on a node, and so do the Pods that need it. |
| `Evicted` events of the same models, again and again | The models that run together on a node do not fit in its `storageLimit`. |
| `status.available` of a group near zero | Its fullest node is nearly full: new models there evict others or wait. |
| `ModelDiskNotMounted` events | The disk of the models is missing on a node, with `requireMountedHostPath`. Its agent restarts every ten minutes until the disk is back. |
| Restarts of `localmodelcache-node-agent` Pods | A node does not download, delete or report while its agent is down. |

```sh
kubectl get events -A --field-selector reason=WaitingForSpace
kubectl get events -A --field-selector reason=Evicted,involvedObject.apiVersion=local.cache.ai/v1alpha1
```

The events of a `LocalModelCache`, which has no namespace, are in the `default` namespace.
