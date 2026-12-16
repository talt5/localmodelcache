# Documentation

LocalModelCache keeps models and compiled GPU kernels on the nodes that use them, so that inference
Pods start fast. If you are new to it, start with [Getting started](getting-started.md).

## User guides

| Guide | Read it to |
| --- | --- |
| [Getting started](getting-started.md) | Go from a cluster without LocalModelCache to a vLLM Pod that reads its model from its node's disk, checking each step. |
| [Install](install.md) | Install with Helm, on OpenShift or in an air-gapped cluster, and change the settings. |
| [Model cache](model-cache.md) | Define node groups, cache models and mount them, pin them, evict them, share them between namespaces, keep them on a shared PVC, and download them with your own credentials or container. |
| [Operations](operations.md) | See what is where, load models before Pods need them, add and remove nodes, change the room on them, retry downloads, clean up and uninstall. |
| [Kernel cache](kernel-cache.md) | Capture what a Deployment compiled and mount it into its later Pods. |
| [Upgrade](upgrade.md) | Move between versions, and what each one asks you to do. |

## Edge cases

[Edge cases](edge-cases.md) tells what happens when things do not go the usual way: nodes join,
leave and come back, disks fill, Pods race evictions, downloads fail, and the controller or a node
agent is down. Read it before you size node groups or plan maintenance.

## Troubleshooting

[Troubleshooting](troubleshooting.md) starts from what you see, such as a Pod that waits in
`ContainerCreating`, a `ModelDownloadError`, a refused cache or a node that keeps filling, and leads
to the cause and the fix. It lists every message of the webhooks and of the controller's events.

## Reference

| Page | Lists |
| --- | --- |
| [Reference](reference.md) | Resources and their columns, status fields and values, events, labels and annotations, the names of what the controller creates, the folders on the nodes, and timers. |
| [Helm values](https://github.com/talt5/localmodelcache/blob/master/charts/localmodelcache/README.md) | Every value of the chart. |
| Samples | Manifests to copy: vLLM with [a model on its node's disk](samples/vllm-node-local.yaml), [a cluster-wide cache](samples/vllm-cluster-cache.yaml), [a shared PVC](samples/vllm-shared-pvc.yaml) or [the kernel cache](samples/vllm-kernel-cache.yaml), and [a download container of your own](samples/storage-container.yaml). |
| [Development](development.md) | Building, testing and releasing LocalModelCache itself. |
