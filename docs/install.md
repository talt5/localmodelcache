# Install

## Requirements

The webhooks need [cert-manager](https://cert-manager.io). Install it first, for example with
`make deploy-cert-manager`.

Models go to the nodes of your [node groups](model-cache.md#define-a-node-group), and the node agent
runs only there.

Outside OpenShift, prepare the host path, `/mnt/models` by default, on those nodes. The node agent and
the download Jobs run as UID and GID 1000, so give it to them:

```sh
mkdir -p /mnt/models/models && chown 1000:1000 /mnt/models /mnt/models/models
```

Download Pods run as UID 1000 whatever user their image names, so a custom download container must
work as that user. The job namespace must not enforce the `restricted` Pod Security Standard.

## Helm

From a checkout:

```sh
helm upgrade -i localmodelcache-crd charts/localmodelcache-crd -n localmodelcache --create-namespace
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache
```

The charts are also published as `oci://ghcr.io/talt5/charts/localmodelcache-crd` and
`oci://ghcr.io/talt5/charts/localmodelcache`.

## OpenShift

Set `openshift.enabled=true` and keep the model cache under `/var`, since
the root filesystem is read-only:

```sh
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache \
  --set openshift.enabled=true \
  --set localmodelcache.localmodelnode.controller.hostPath=/var/mnt/models
```

If each node has a disk mounted for the models, add
`--set localmodelcache.localmodelnode.controller.requireMountedHostPath=true`, so that
[none goes to the node's own disk](operations.md#keep-models-off-the-nodes-own-disk) when the disk is
missing.

This creates the SecurityContextConstraints the node agent and the download Jobs need and pins
every Pod to its SCC. See [the chart README](https://github.com/talt5/localmodelcache/blob/master/charts/localmodelcache/README.md)
for all values.

## Air-gapped clusters

Each [release](https://github.com/talt5/localmodelcache/releases) has a bundle for `linux/amd64` with the
charts and every image, including cert-manager. Its README describes the installation. This
documentation is in it as a ZIM file, for [Kiwix](https://kiwix.org).

## Without Helm

`make deploy` applies `config/default`: the CRDs, the controller and both node
agents, in the `localmodelcache` namespace.

## Settings

The controller reads its settings from the `localmodelcache-config` ConfigMap in its own
namespace:

| Key | Configures |
| --- | --- |
| `localModel` | The download Job namespace, image and tolerations, `fsGroup`, whether the controller creates the PVCs workloads mount (`disableVolumeManagement`), and whether models may go to the node's own disk (`requireMountedHostPath`). |
| `storageInitializer` | Resources and CA bundle of the download container. The CA bundle is a ConfigMap with the key `cabundle.crt`, in the job namespace and in the namespace of each shared-PVC cache. |
| `credentials` | Where download Jobs find storage credentials. |
| `kernelcache` | Kernel capture, prefetch, registry and artifact signing. |
