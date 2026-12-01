# Upgrade

## From v0.4.1 to v0.5

Upgrade the CRD chart first, then `localmodelcache`. A `LocalModelNodeGroup` can now evict models
that no Pod uses to make room for new ones; see [Evict unused models](model-cache.md#evict-unused-models).
Its `eviction.policy` is `None` by default, so nothing changes until you set one. The node groups now
have a status subresource, and the controller writes `status.used` and `status.available`. The
controller needs to create Events (`events.k8s.io`), which the chart's role grants.

Before you roll back, set the policies back to `None`: the older controller does not read the
status, so it downloads every evicted model again.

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
