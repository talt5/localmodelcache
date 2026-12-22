# Getting started

This walkthrough takes a cluster without LocalModelCache to a vLLM Pod that reads its model from its
node's disk. After each step it shows what to check before you go on. It uses the sample
[vllm-node-local.yaml](samples/vllm-node-local.yaml). [Install](install.md) and
[Model cache](model-cache.md) explain each step in full.

## What you need

- A Kubernetes or OpenShift cluster, `kubectl`, Helm 3 and a checkout of this repository.
- [cert-manager](https://cert-manager.io) for the webhooks. `make deploy-cert-manager` installs it.
- One or more nodes with room on their disk for the models.
- A GPU node for vLLM. Without one, follow the steps up to the workload and then
  [check the model with a small Pod](#without-a-gpu).

## 1. Choose the nodes that store models

Label each node that keeps models. The sample's node group in step 3 selects this label:

```sh
kubectl label node <node> local.cache.ai/node=worker
```

Outside OpenShift, also create the folder on each of those nodes and give it to UID and GID 1000, the
user of the node agent and of the downloads:

```sh
# On the node
mkdir -p /mnt/models/models && chown 1000:1000 /mnt/models /mnt/models/models
```

On OpenShift the root filesystem is read-only, so the models go to `/var/mnt/models`, which the chart
prepares.

## 2. Install

```sh
helm upgrade -i localmodelcache-crd charts/localmodelcache-crd -n localmodelcache --create-namespace
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache
```

On OpenShift, install the second chart with these flags instead:

```sh
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache \
  --set openshift.enabled=true \
  --set localmodelcache.localmodelnode.controller.hostPath=/var/mnt/models
```

**Check:** the controller runs. The node agents run on no node until there is a node group:

```sh
kubectl get deployment,daemonset -n localmodelcache
```

## 3. Create the node group and the cache

The sample creates:

- the node group `gpu`: the labelled nodes, each of which holds up to 200Gi of models;
- the namespace cache `qwen3` in `inference`, which gives Pods there the claim `qwen3-gpu`;
- a vLLM Deployment that mounts that claim.

```sh
kubectl create namespace inference
kubectl apply -f docs/samples/vllm-node-local.yaml
```

On OpenShift, apply it with the path of step 1:

```sh
sed 's|path: /mnt/models|path: /var/mnt/models|' docs/samples/vllm-node-local.yaml | kubectl apply -f -
```

**Check** the node group. `kubectl get localmodelnodegroups` shows its limit, the space used on its
fullest node and its eviction policy. A node agent now runs on each of its nodes:

```sh
kubectl get pods -n localmodelcache -o wide -l control-plane=localmodelcache-node-agent
```

If a labelled node has no agent, see
[A node has no node agent](troubleshooting.md#a-node-has-no-node-agent).

**Check** the cache:

```sh
kubectl get localmodelnamespacecache qwen3 -n inference -o yaml
```

`status.persistentVolumeClaims` lists `qwen3-gpu`. The cache is not pinned, so no node downloads the
model until a Pod needs it: `status.nodeStatus` shows `ModelOnDemand` for the nodes that have no Pod
that mounts it.

## 4. Watch the Pod wait for its model

The scheduler places the vLLM Pod on a node of the group, because the claim's volume can only be
mounted there. The node agent of that node sees the Pod, the controller adds the model to the node,
and a download Job starts. The Pod waits in `ContainerCreating` until the download ends:

```sh
kubectl get pods -n inference -o wide
kubectl get events -n inference --field-selector reason=FailedMount
```

While the model downloads, the Pod's events say
`hostPath type check failed: <hostPath>/models/<storage key> is not a directory`. That is expected:
the model's folder appears only once the download is complete, so the Pod never reads half a model.
If the download fails, a `ModelDownloadError` event on the Pod says why:

```sh
kubectl get events -n inference --field-selector reason=ModelDownloadError
```

Follow the download:

```sh
kubectl get localmodelnamespacecache qwen3 -n inference -o jsonpath='{.status.nodeStatus}'
kubectl get jobs -n localmodelcache-jobs -l model=qwen3
kubectl logs -n localmodelcache-jobs job/<job name> -f
```

On the Pod's node, the cache shows `ModelDownloadPending`, then `ModelDownloading`, then
`ModelDownloaded`. The Pod starts on the kubelet's next try to mount the model, at most about two
minutes later. If it waits longer, see
[A Pod waits in ContainerCreating](troubleshooting.md#a-pod-waits-in-containercreating).

## 5. Use the model

```sh
kubectl port-forward -n inference deployment/qwen3 8000:8000
# In another terminal:
curl -s localhost:8000/v1/models
```

`kubectl get localmodelnodegroups` now counts the model on the node that holds it.

## 6. Scale out, or load the model everywhere first

A second Pod on a node that holds the model starts at once. A Pod on another node waits for the model
to download there:

```sh
kubectl scale deployment qwen3 -n inference --replicas=2
```

To have the model on every node of the group before Pods need it, pin the cache:

```sh
kubectl label localmodelnamespacecache qwen3 -n inference local.cache.ai/pinned=true
kubectl get localmodelnamespacecache qwen3 -n inference -o jsonpath='{.status.copies}'
```

Every node downloads it, and `copies.available` reaches `copies.total`. A pinned model is never
evicted. See [Where models download](model-cache.md#where-models-download).

## Without a GPU

vLLM cannot serve without a GPU, so delete its Deployment: `kubectl delete deployment qwen3 -n
inference`. Any Pod that mounts the claim brings the model to its node. This one lists the files and
exits:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: model-check
  namespace: inference
spec:
  restartPolicy: Never
  containers:
    - name: check
      image: busybox:1.36
      command: ["sh", "-c", "ls -l /model && du -sh /model"]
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

It waits in `ContainerCreating` while the model downloads, like the vLLM Pod. Read its log once it
completes: `kubectl logs -n inference model-check`. The model stays on the node after the Pod ends,
for the next Pods that need it.

## Clean up

A cache cannot be deleted while a Pod mounts its claim, so delete the workloads first:

```sh
kubectl delete deployment qwen3 -n inference
kubectl delete pod model-check -n inference --ignore-not-found
# Once their Pods are gone:
kubectl delete localmodelnamespacecache qwen3 -n inference
kubectl delete localmodelnodegroup gpu
```

If the cache is refused with `is in use`, a Pod still mounts the claim: wait for it to stop and try
again. The node agents delete the model's folder from every node once no cache of its source is left.

## Next steps

- [Model cache](model-cache.md): sharing models between namespaces, eviction policies, shared PVCs,
  private sources and custom download containers.
- [Operations](operations.md): the tasks of running it day to day.
- [Edge cases](edge-cases.md) and [Troubleshooting](troubleshooting.md).
