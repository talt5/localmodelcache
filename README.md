# LocalModelCache

[![Release](https://img.shields.io/github/v/release/talt5/localmodelcache)](https://github.com/talt5/localmodelcache/releases)
[![Go Test](https://github.com/talt5/localmodelcache/actions/workflows/go.yml/badge.svg?branch=master)](https://github.com/talt5/localmodelcache/actions/workflows/go.yml)
[![License](https://img.shields.io/github/license/talt5/localmodelcache)](LICENSE)

**Keep models and compiled GPU kernels on the nodes that use them, so that inference Pods start fast.**

LocalModelCache works with any workload that can mount a PVC, such as a vLLM Deployment or your own
server. It does not serve models itself.

- **Model cache:** downloads a model to a node when a Pod there needs it, or to every node of a group
  for a pinned cache, and gives Pods a PVC to mount. A full node evicts the models that no Pod on it
  uses.
- **Shared storage:** or imports it once into a ReadWriteMany PVC of yours.
- **Kernel cache:** captures what a Deployment compiled, such as vLLM's `torch.compile` cache, as an OCI
  image and mounts it into its later Pods on the same GPU model. Models that run on several nodes
  with a LeaderWorkerSet get a cache for each node of a group.
- **OpenShift and air-gapped clusters:** SecurityContextConstraints are included, and each release has an
  offline bundle.

```mermaid
flowchart LR
  source[("Model source<br/>hf://, s3://, gs://, …")]
  cache["LocalModelNamespaceCache"] --> controller["Controller"]
  controller -- "lists the models of each node" --> agent
  controller -- "creates" --> pvc["PVC"]
  subgraph node["Each node of the group"]
    agent["Node agent"] -- "starts" --> job["Download Job"]
    job --> disk[("Local disk")]
    disk --- pvc
    pvc --> pod["vLLM Pod"]
  end
  source --> job
```

## Quick start

You need [cert-manager](https://cert-manager.io), and a host path on the nodes that
[the agent can write to](docs/install.md#requirements).

On OpenShift, add [these flags](docs/install.md#openshift), and set the `path` in the sample to
`/var/mnt/models`.

```sh
# Install
helm upgrade -i localmodelcache-crd charts/localmodelcache-crd -n localmodelcache --create-namespace
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache

# Choose the nodes that store models
kubectl label node <node> local.cache.ai/node=worker

# Cache a model and serve it with vLLM
kubectl create namespace inference
kubectl apply -f docs/samples/vllm-node-local.yaml

# The vLLM Pod waits in ContainerCreating while the model downloads to its node.
kubectl get localmodelnamespacecache qwen3 -n inference -o jsonpath='{.status.nodeStatus}'
```

A workload then mounts the model like any other volume:

```yaml
volumes:
  - name: model
    persistentVolumeClaim:
      claimName: qwen3-gpu   # <cache>-<node group>
      readOnly: true
```

## Compatibility

For v0.8.0.

| Dependency | Works with | Tested |
| --- | --- | --- |
| Kubernetes | 1.35 or later | 1.35 with containerd (kind and k3s) and with CRI-O (minikube) |
| OpenShift | 4.22 or later | 5.0 (OpenShift Local, one node without a GPU): the model cache, the kernel cache with a stand-in runtime under `restricted-v2` and `anyuid`, LeaderWorkerSets, and the upgrade from v0.6.0 |
| vLLM | Any version for the model cache, 0.23 or later for the kernel cache | 0.35.0: one GPU, two GPUs with tensor, pipeline or data parallelism, and two nodes |
| SGLang | Any version for the model cache, 1.0 or later for the kernel cache | 1.0.1, one GPU |
| LeaderWorkerSet | Optional, v1.1.0 or later, for the kernel cache of multi-node groups. With Ray, the workers are cached only in groups of 2 nodes | v1.1.0, with vLLM's multi-node mode and with Ray 2.61.0 |
| KAI Scheduler | Optional. The kernel cache adds no node selector, affinity or GPU request to Pods | v0.19.2, with whole GPUs, GPU fractions and LeaderWorkerSets |
| cert-manager | 1.x, one that supports your Kubernetes version | v1.17.0, which is in the air-gapped bundle |
| Helm | 3 or later | 4.2 |
| Registry for kernel cache images | Any OCI registry. It must allow deletion, unless `imagePolicy` is `retain` | Distribution (`registry:2`), the integrated registry of OpenShift |
| Nodes | amd64 or arm64, but amd64 only for the air-gapped bundle | Both, the kernel cache on arm64 only without a GPU |
| GPU for the kernel cache | NVIDIA, with a driver for the CUDA version of the runtime's image: 13.2 for vLLM 0.35.0, 13.4 for SGLang 1.0.1 | T4, RTX PRO 4500 |

Also not tested: more than two GPUs for one Pod, groups of more than two nodes, GPUs split by MIG, AMD
and Intel GPUs, OpenShift with a GPU or with several nodes, Quay and Harbor.

## Documentation

[All documentation](docs/README.md), by section:

| Guide | Covers |
| --- | --- |
| [Getting started](docs/getting-started.md) | From an empty cluster to a vLLM Pod that reads its model from its node, step by step |
| [Install](docs/install.md) | Helm, OpenShift, air-gapped clusters, settings |
| [Model cache](docs/model-cache.md) | Node groups, pinning, eviction, mounting, shared PVCs, credentials, teams |
| [Operations](docs/operations.md) | Loading models ahead, adding and removing nodes, resizing, retries, cleanup, uninstalling |
| [Kernel cache](docs/kernel-cache.md) | Turning it on, opting in Deployments and LeaderWorkerSets |
| [Upgrade](docs/upgrade.md) | Moving between versions |
| [Edge cases](docs/edge-cases.md) | What happens when nodes come and go, disks fill, downloads fail or a component is down |
| [Troubleshooting](docs/troubleshooting.md) | From a symptom to its cause and fix, with every webhook and event message |
| [Reference](docs/reference.md) | Status values, events, labels, names, folders and timers |
| [Development](docs/development.md) | Building, testing, releasing |
| [Samples](docs/samples) | Manifests to copy |
| [Helm values](charts/localmodelcache/README.md) | Every value of the chart |

## Resources

The API group is `local.cache.ai/v1alpha1`.

| Resource | Scope | What it does |
| --- | --- | --- |
| `LocalModelNodeGroup` | cluster | A set of nodes, and the local volume on each of them, that holds cached models, and how a full node evicts them. |
| `LocalModelCache` | cluster | Downloads a model to the nodes of its node groups, and gives workloads a PVC to mount in every namespace it selects. |
| `LocalModelNamespaceCache` | namespace | Downloads a model to the nodes of its node groups, or into a ReadWriteMany PVC you provide, and gives workloads in its namespace a PVC to mount. |
| `ClusterStorageContainer` | cluster | Sets the container, env and credentials that download models of a URI prefix, and can map a prefix of your own to a real one. |
| `KernelCacheNodeGroup` | cluster | The nodes that get kernel cache images. |
| `KernelCache`, `KernelCacheCapture` | namespace | A captured kernel cache, and the capture that produced it. The controller creates them. |

The controller also keeps a `LocalModelNode` and a `KernelCacheNode` for the nodes that these use.

## Project

LocalModelCache is a fork of [KServe](https://github.com/kserve/kserve) trimmed to its model-management
features, with no InferenceService or LLMInferenceService. Both can run on one cluster.

[Contributing](CONTRIBUTING.md) · [Security](SECURITY.md) · [License](LICENSE) · [Notice](NOTICE)
