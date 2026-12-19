# Live test suite for the kernel cache

Unit tests cover the decisions, and the fake client and envtest cover the wiring. Only real runtimes on
real GPUs show that a cache is captured, loads and is used. Run this suite before a PR that changes
capture, linking, matching, the identity, the webhook's environment, the LeaderWorkerSet support or the
capture image, and before a release. Run the cases that the change can touch; run all of them for a
release.

`scripts/live/` has what the last run used: `install.sh` installs the charts with images built from the
checkout, `gen-workloads.sh` writes each workload, and `run-case.sh` runs one case from a cold start to a
warm start and logs what to check. Machines and cluster setup are in [cloud-gpu.md](cloud-gpu.md).

## Machines

Four machines cover every case: three nodes with one GPU each (`g7.2xlarge` spot, RTX PRO 4500) and a k3s
server without a GPU (`m7i.2xlarge` on demand), in one zone. Give the GPU nodes 200 GB disks: the vLLM
image, the SGLang image and two models take about 150 GB. On December 19, 2026 the whole suite took
about an hour and three quarters and cost about $4.50. Pull the runtime images and download the models
on the nodes while the images of the checkout build on the server (about 10 minutes).

- Models on each GPU node in `/mnt/models` (owned by UID 1000): `Qwen/Qwen3-4B` everywhere, and
  `Qwen/Qwen3-14B-FP8` on one node for DeepGEMM (FP8 on Hopper and Blackwell).
- Runtimes: `vllm/vllm-openai:<version>` and `lmsysorg/sglang:<version>`, the versions of `## Compatibility`
  in `README.md` and the newest.
- Cluster: k3s with the NVIDIA runtime, NVIDIA's device plugin, cert-manager, LWS, a `registry:2` with
  deletion enabled, the charts with `kernelcache.enabled`, a `KernelCacheNodeGroup` of the GPU nodes, and
  a `RAY_AUTH_TOKEN` Secret for the Ray cases.

## Cases

| Case | Workload | What it covers |
| --- | --- | --- |
| `fp8` | Deployment, vLLM, Qwen3-14B-FP8, one GPU | DeepGEMM's kernels, FlashInfer autotuning, the CUDA driver's cache |
| `fp8-today` | `fp8` with each cache variable pointed outside the cache path | What the cache holds without the webhook's cache variables; compare its warm start with `fp8`'s |
| `bf16` | Deployment, vLLM, Qwen3-4B | The plain case |
| `sgl` | Deployment, SGLang, Qwen3-4B | `SGLANG_CACHE_DIR`; that SGLang starts with every variable that the webhook sets |
| `pp3` | LWS, vLLM's own multi-node mode, `--pipeline-parallel-size 3`, size 3 | A cache per place; each rank's own compiled code |
| `tp2` | LWS, vLLM's own multi-node mode, `--tensor-parallel-size 2`, size 2 | Tensor parallel across nodes |
| `dp2` | LWS, vLLM data parallel across nodes (`--data-parallel-size 2 --data-parallel-size-local 1`, the worker `--headless --data-parallel-start-rank 1`), size 2 | A worker that runs an engine of its own |
| `ray2` | LWS, Ray, `--tensor-parallel-size 2`, size 2 | Ray workers capture and load the caches of their place |
| `ray3` | LWS, Ray, `--pipeline-parallel-size 3`, size 3 | Ray workers of groups of 3 or more are skipped with a `KernelCacheSkipped` event; the leader captures |

Add these when the change touches them:

- Several GPU models: a node of another model (a `g6.xlarge` L4 or `g4dn.xlarge` T4) in the same
  group. The Pod captures on the new model and loads on the old one.
- CPU: vLLM's CPU image on the server node (`vllm/vllm-openai-cpu`), with the kernel cache on a node
  group of CPU nodes.
- OpenShift (SCCs, `HOME=/`, the integrated registry): OpenShift Local, see [clusters.md](clusters.md).
- Upgrade: install the last release, capture, upgrade to the checkout, and check that the caches captured
  before still load (`Directly load AOT`) and that nothing is captured again unless the upgrade note says
  so.
- Deletion: delete a `KernelCache` and its `KernelCacheCapture`; the image and its signature leave the
  registry, and the next Pod captures again.

## Each case

`run-case.sh <case> <size>` does these steps and logs each (`WANT_KC=1 run-case.sh ray3 3`, since only the
leader of `ray3` captures):

1. Cold start: apply the workload, wait for every Pod to run and the leader to be ready. Record
   created-to-ready, the engine's init time and `torch.compile` time.
2. Capture: wait for a `Complete` `KernelCacheCapture` and a `Ready` `KernelCache` for each place
   (`<name>-kcc-<revision>[-w<index>]-<gpu>`), and note `cacheSizeBytes`.
3. Warm start: delete the Pod (for an LWS, its leader: LWS recreates the group) and wait again.
4. Check on each Pod:
   - the linker's termination message names the cache it loaded (`kernelCache`), and
     `local.cache.ai/kernelcache-usage` lists it;
   - the runtime's log: vLLM says `Directly load AOT` and does not say `Compiling model again`;
     DeepGEMM's warmup and FlashInfer's autotuning take seconds at most;
   - no `KernelCacheIgnored` event, and the `kernel-cache-check` container ends `Used`;
   - what the cache image holds, from the source mount `/var/run/gkm/kernel-cache/<n>/io.vllm.cache`:
     `torch_compile_cache`, `deep_gemm`, `nv`, `triton`, `inductor`, `flashinfer`, `sglang`, as the
     runtime wrote them;
   - an inference request answers.
5. Delete the workload, so that the next case has the GPUs.

Also check, once per run: no `Reconciler error` in the controller's and agents' logs, and the Pods carry
the environment that the webhook sets (`VLLM_CACHE_ROOT` and the variables in
[Settings of the runtime](../../../../docs/kernel-cache.md#settings-of-the-runtime)).

## Results

Write a table of created-to-ready, cold and warm, per case, the image size, and what each warm start
logged, into the PR. Compare warm with warm: a cold start downloads and reads the weights for the first
time.

The run of December 19, 2026 (vLLM 0.35.0, SGLang 1.0.0, RTX PRO 4500), as a baseline. Seconds from
created to ready, and in brackets the leader engine's init time, cold then warm:

| Case | Cold | Warm | Notes |
| --- | --- | --- | --- |
| `fp8` | 371 (159) | 89 (25) | Image 150 MB, 101 MB of it the CUDA driver's cache |
| `fp8-today` | 231 (150) | 138 (63) | Image 26 MB; FlashInfer autotunes (14 s) and CUDA graphs take 28 s |
| `sgl` | 188 | 181 | Loads; SGLang 1.0 with Qwen3-4B gains little |
| `pp3` | 325 (107) | 94 (24) | Three caches of 128 to 143 MB |
| `tp2` | 183 (85) | 100 (33) | |
| `dp2` | 159 (76) | 93 (24) | |
| `ray2` | 166 (87) | 109 (32) | |
| `ray3` | 201 (100) | 176 (88) | One cache, the leader's; the workers compile again, as designed |

## Traps

- One GPU per node: a group of size 3 needs all three nodes, so run the LWS cases one after the other.
- Ray: the `vllm/vllm-openai` image has no Ray. `pip install ray==<version>` at the start of the
  command works, but adds to every start; an image that adds Ray is faster.
- vLLM data parallel across nodes needs `--data-parallel-address` and `--data-parallel-rpc-port` on both
  templates, and only the leader serves. The tested run gives the address as an IP (`hostname -i` on
  the leader, `getent hosts $(LWS_LEADER_ADDRESS)` on the worker), since the leader binds its own
  sockets there. Pass `--api-server-count 1` too, and run it with urllib3 2: the image ships urllib3 1.26,
  which reads the port 0 that vLLM binds as no port and fails with `Invalid zmq path: tcp://...:0`.
  `gen-workloads.sh dp2` does all three.
- `HF_HUB_OFFLINE=1` with a model path keeps the starts from reaching Hugging Face. Name the model the
  same way in the cold and the warm start: vLLM's compile hash includes it.
- Watch the disks of the GPU nodes: two runtime images and two models leave about 50 GB of 200 GB.
