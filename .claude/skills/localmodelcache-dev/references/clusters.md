# Local test clusters

Check what runs with `scripts/clusters.sh` before you start a cluster and after you stop one. OpenShift Local needs most of a laptop's memory: on such a machine run one cluster at a time, and stop the other first. envtest, builds and `make precommit` also go faster with no cluster running.

Keep kubeconfigs, the kind binary, image tarballs and logs in the scratchpad.

## Test images

Build thin images from the last release with binaries of your checkout. That takes seconds instead of a full image build:

```sh
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -o <scratchpad>/img/manager ./cmd/localmodel   # amd64 on x86 nodes
printf 'FROM ghcr.io/talt5/localmodelcache-controller:<release>\nCOPY manager /manager\n' > <scratchpad>/img/Dockerfile
docker build -t localhost/lmc-controller:<new tag> <scratchpad>/img
```

The same works for `./cmd/localmodelnode` (`localmodelcache-node-agent`) and `./cmd/kernelcachenode` (`localmodelcache-kernelcache-agent`). For the capture image, copy `kernelcache/mcv/capture-entrypoint.py` onto `localmodelcache-mcv:<release>-minimal`, or build `--target mcv-minimal` from `kernelcache/mcv/mcv.Dockerfile` (needed when the published image lacks your architecture; check with `docker manifest inspect`).

- Give every build a new tag. Install with `helm upgrade ... --force-conflicts`, then check the image of the running Pod before you trust a result. A run on the old image does not count.
- Chart values: `localmodelcache.localmodel.controller.image` and `.tag`, `localmodelcache.localmodelnode.controller.image` and `.tag`, `localmodelcache.kernelcachenode.controller.image` and `.tag`, `localmodelcache.kernelcache.mcvImage` and `.mcvTag`.
- The released chart from GHCR needs the version with its `v`: `--version v0.6.0`.

## kind (plain Kubernetes, several nodes)

- kind v0.31.0 from its GitHub release for your OS and architecture, node image `kindest/node:v1.35.0`, a control plane and 2 or 3 workers, cluster name `lmc`, its own kubeconfig: `kind create cluster --name lmc --config <file> --kubeconfig <scratchpad>/kubeconfig`.
- Load images with `docker save <image> | docker exec -i <node> ctr -n k8s.io images import -`. `kind load` fails with containerd config v4.
- Prepare the model folder on each worker: `chown 1000:1000`, since the node agent and the download Jobs run as UID 1000. When you touch file handling, test with different owners on different nodes.
- Label the workers `local.cache.ai/node=worker` and create a node group: `local: {path: /mnt/models}`, `storageClassName: local-storage`, and a node affinity on that label. The node agent runs only on the nodes of a `LocalModelNodeGroup`.
- Install cert-manager with `make deploy-cert-manager`, then the charts with `make deploy-helm` or `helm upgrade -i` and the image values above.
- The kernel cache agent runs only on nodes of a `KernelCacheNodeGroup`. Create one, and set `localmodelcache.kernelcache.defaultNodeGroup` to it.
- A registry for kernel cache images: a `registry:2` container on the `kind` network, with `REGISTRY_STORAGE_DELETE_ENABLED=true` to test image deletion. To pull from it over plain HTTP, containerd 2.2 needs `config_path` set for both `io.containerd.grpc.v1.cri".registry` and `io.containerd.transfer.v1.local`, and the chart `kernelcache.registry.insecure: true`.
- S3 test server: MinIO images are no longer published. `chrislusf/seaweedfs:3.97` with `server -dir=/data -s3 -s3.config=<json with identities>` checks keys. Set `enableServiceLinks: false`, or a Service named `s3` injects `S3_PORT` and SeaweedFS crashes. Upload with `amazon/aws-cli --endpoint-url`. The chart's credential settings expect Secrets with `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY`.
- Right after Docker Desktop starts, its registry proxy can time out for a few minutes. GHCR blob pulls are flaky in general: pre-pull big images on the node with `crictl pull`. containerd pulls three layers at a time, so on a slow network one big image holds up the other Pods' pulls.
- Cleanup: `kind delete cluster --name lmc`, then check `docker ps -a`. Docker Desktop has brought deleted kind containers back: restart it and check again. Then remove the images you pulled or built.

## OpenShift Local (CRC)

- **Always `unset KUBECONFIG` before any `crc` command.** With it set, `crc stop` strips its entries from that file, and it once emptied `~/.crc/machines/crc/kubeconfig`. Restore it with `ssh -i ~/.crc/machines/crc/id_ed25519 -p 2222 core@127.0.0.1 'cat /opt/kubeconfig'`.
- For kubectl, `export KUBECONFIG=~/.crc/machines/crc/kubeconfig`. For `oc`, also `eval "$(crc oc-env)"`.
- `crc start` prints the kubeadmin password. Never save its output; if you did, read it through `grep -v -i -E 'password|kubeadmin'` and delete the file.
- `crc start` can log an SSH timeout while the API server is still coming up. Check `crc status` and wait for the node to be Ready before calling it failed.
- Stop the VM at the end with `crc stop`. Never `crc delete` an instance you did not create, or install another CRC without asking: it can hold the maintainer's own setup and workloads. Leave namespaces that are not yours alone.
- Build test images inside the VM: copy the cross-compiled binary in with `scp -P 2222 -i ~/.crc/machines/crc/id_ed25519 ... core@127.0.0.1:`, then `sudo podman build` the thin image. Or `oc new-build --binary --strategy=docker` and push to `image-registry.openshift-image-registry.svc:5000/<namespace>`.
- The VM is small:
  - Memory requests sit near 100%, so download Jobs stay Pending. Scale other workloads to 0 during a test and back afterwards, and run several test Pods one by one. To change the controller's image, scale it to 0, then to 1. `helm upgrade` keeps `replicas: 0` after a `kubectl scale`.
  - The disk is nearly full: use tiny models (`hf://hf-internal-testing/tiny-random-gpt2`) and never create more than about 100 MB of objects, or the API server thrashes for minutes.
  - `registry.access.redhat.com/ubi9/ubi-minimal:latest` is usually cached: give test Pods `imagePullPolicy: IfNotPresent`.
- To test controller RBAC without upgrading the installed release, apply the generated `config/rbac/<x>/role.yaml` under a temporary name, bind it to a scratch ServiceAccount, and run the code with `rest.Config.Impersonate.UserName`. `oc ... --token=` on top of the admin kubeconfig still authenticates as admin through the client certificate.
- The integrated registry answers a manifest DELETE by digest with 401, even for a namespace admin. Deleting the ImageStreamTag (`imagestreamtags: delete`) removes the image; the ImagePruner frees the storage later.
- Kernel capture works without a GPU with a fake `torch_aot_compile/<hash>/rank_0_0/model` folder under the runtime's `VLLM_CACHE_ROOT`. `crictl stopp` on a Pod sandbox mimics a reboot.

Scenarios worth repeating for model cache changes: upgrade from the last release and roll back; Pods in two namespaces reading one copy; a delete refused while the model is in use; the namespace label removed under a running Pod and restored; a namespace deleted and recreated; moving from a namespace cache to a cluster cache; a deleted cache leaves no PV, PVC or files; no RBAC or owner-reference errors in the controller log.

## Small traps

- `kubectl get -w --output-watch-events -o jsonpath=...` matches nothing, because the object is wrapped in an event. To see every version of an object, read the controller's log or watch it in an envtest spec with `client.NewWithWatch`.
- A test object named `y` is YAML `true`: kubectl fails with "cannot unmarshal bool".
- After `git mv` of a Python package, delete its leftover `__pycache__` folder, or setuptools fails.
