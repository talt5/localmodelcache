# GPU tests on a cloud VM

GPU behaviour (kernel caches, GPU models, KAI fractions, MIG) needs real GPUs. These steps ran on GCP and AWS in December 2026: k3s on one or more spot VMs, with the images built from the checkout.

## Before you create anything

- Ask the maintainer for the account, the region, the budget and approval. Ask again before any quota increase: new accounts usually have no GPU quota, and requests are often cut or denied.
- On AWS, every instance with two or more GPUs has 48 vCPUs (`g4dn`, `g5`, `g6`, `g7` `.12xlarge`), so tensor parallel tests need a G quota of 48.
- Spot capacity for small GPUs comes and goes by zone and by hour. Loop over zones, look at the placement score (AWS) or try the next zone (GCP), and take another GPU type before raising the budget.
- Tag or label every resource with one purpose value, and write each start, stop and price into a cost ledger in the scratchpad.
- Make every VM end itself: on AWS, shutdown behaviour `terminate` and `shutdown -h +<minutes>` in the user data; on GCP, `--max-run-duration` with `--instance-termination-action`. A pause in your work (a usage limit) must not leave VMs running.
- Never upload a pull secret or other credentials of the maintainer to a VM.

## Machines that worked

| GPU | AWS | GCP | Notes |
| --- | --- | --- | --- |
| T4 16 GB (sm_75) | `g4dn.xlarge` | `n1-standard-4` + T4 | vLLM needs `--dtype half`. Qwen3-4B fits, Qwen3-8B does not. |
| L4 24 GB | `g6.xlarge` | `g2-standard-4` | Often out of spot capacity. |
| RTX PRO 4500 32 GB (Blackwell) | `g7.2xlarge` | | Has spot capacity when the others do not. |
| CPU only, Intel and AMD | `m7i.2xlarge`, `c5a.2xlarge` | | For CPU model tests. |

Images: AWS "Deep Learning Base OSS Nvidia Driver GPU AMI (Ubuntu 24.04)", GCP Deep Learning VM `common-cu129-ubuntu-2404-nvidia-580`. Both have the driver and the NVIDIA container toolkit, but no Docker. vLLM 0.35 images need a CUDA 13 driver.

Put the k3s server on an on-demand VM when the GPU nodes are spot, and pin the controller there: a spot node can be reclaimed mid-test.

## k3s with the NVIDIA runtime

Run on the server VM, over SSH with `nohup` (SSH sessions drop):

```bash
set -euo pipefail
V=v1.35.11+k3s1; VE=${V//+/%2B}; IP=$(hostname -I | cut -d' ' -f1)
curl -fsSLo k3s "https://github.com/k3s-io/k3s/releases/download/$VE/k3s"
curl -fsSLo sums "https://github.com/k3s-io/k3s/releases/download/$VE/sha256sum-amd64.txt"
grep ' k3s$' sums | sha256sum -c -
sudo install -m 0755 k3s /usr/local/bin/k3s
sudo mkdir -p /etc/rancher/k3s /var/lib/lmc-registry
sudo tee /etc/rancher/k3s/config.yaml >/dev/null <<C
node-name: lmc-gpu
default-runtime: nvidia
disable: [traefik]
write-kubeconfig-mode: "0644"
C
# Pull test images from the registry below over plain HTTP.
printf 'mirrors:\n  "%s:5000":\n    endpoint: ["http://%s:5000"]\n' "$IP" "$IP" | sudo tee /etc/rancher/k3s/registries.yaml
sudo tee /etc/systemd/system/k3s.service >/dev/null <<C
[Unit]
After=network-online.target
Wants=network-online.target
[Service]
Type=notify
ExecStart=/usr/local/bin/k3s server
KillMode=process
Delegate=yes
LimitNOFILE=1048576
TasksMax=infinity
Restart=always
[Install]
WantedBy=multi-user.target
C
sudo systemctl daemon-reload && sudo systemctl enable --now k3s
```

Then:

- A registry: a `registry:2` Deployment with `hostNetwork: true`, `REGISTRY_STORAGE_DELETE_ENABLED=true` and a `hostPath` volume at `/var/lib/lmc-registry`. For a registry with TLS instead, make a test CA and a certificate whose SAN is the server's private IP.
- NVIDIA's static device plugin manifest (`nvidia-device-plugin.yml` of `k8s-device-plugin` v0.20.2), cert-manager, and Helm (checksum-verified from `get.helm.sh`).
- Label the nodes for the node groups (`local.cache.ai/node=worker`, and the label of your `KernelCacheNodeGroup`), and set `defaultNodeGroup`.
- Chart values for the kernel cache with that registry:

  ```yaml
  localmodelcache:
    kernelcache:
      enabled: true
      defaultNodeGroup: <group>
      registry: {endpoint: "<server private IP>:5000", insecure: true, auth: {type: none}}
  ```

Other nodes join as k3s agents with the server's token: never print the token or the files and lines that hold it. If an agent's start script stops k3s, it cancels k3s's own start at boot, so start it once by hand afterwards.

## Images from the checkout

Copy the checkout to the server (`git archive HEAD | ssh ... tar x`), install `docker.io` and `docker-buildx` there, then build and push:

```bash
R=<server private IP>:5000/lmc
sudo docker build -t $R/localmodelcache-controller:$TAG -f localmodel.Dockerfile .
sudo docker build -t $R/localmodelcache-node-agent:$TAG -f localmodel-agent.Dockerfile .
sudo docker build -t $R/localmodelcache-kernelcache-agent:$TAG -f kernelcache-agent.Dockerfile .
sudo docker build --target mcv-minimal -t $R/localmodelcache-mcv:$TAG-minimal -f kernelcache/mcv/mcv.Dockerfile .
```

Push each, and set the image values from `references/clusters.md`. A full build took about 10 minutes on an 8-vCPU server. For a quicker loop, build thin images from the release (as in `references/clusters.md`) with podman and import them with `sudo k3s ctr -n k8s.io images import -`.

## Fake GPUs, without hardware

To test GPU model logic on kind:

- Give each node its own linker image under one tag, with `ENV KERNEL_CACHE_DRIVER_ROOT=/fake` and a file `/fake/gpus/<pci address>/information` that holds `Model: <name>`, as the driver writes it.
- Point the kernel cache agent at a fake folder through its `DriverRoot` field (for example a `go build -overlay` that sets it from an environment variable).
- Patch `nvidia.com/gpu` into the Node's status capacity for Pods that request a GPU.

## Traps

- Disks restored from a snapshot (AWS EBS) read at about 10 MB/s until each block has been read once. The first vLLM start took minutes to load weights. Read the files once before you measure, or compare cold and warm on the same disk.
- SSH drops often. Run long jobs with `nohup` on the VM and poll them, with retries in your SSH wrapper.
- Your public IP can change between commands. Refresh the security group or firewall rule that allows SSH before each retry.
- In zsh, `$IDS` with several instance IDs is one word. Pass them one by one.

## Cleanup

Delete everything, then list each kind of resource and check that nothing of yours is left:

- AWS: instances (and terminate the ones that are only stopped), volumes, security groups, key pairs, spot requests (a one-time request can stay `active` after its instance ended: cancel it), Elastic IPs, AMIs and snapshots.
- GCP: instances, disks (a boot disk kept with `auto-delete=no`), firewall rules, and the `ssh-keys` entry that `gcloud compute ssh` added to the project metadata.

Write the total into the ledger and the report.
