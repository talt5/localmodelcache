# Testing the kernel cache with real runtimes

Unit tests cover the decisions. Only a real runtime shows whether a cache loads, so a change to capture, linking or matching also runs with vLLM (first) and SGLang. The versions tested for the current release are in `## Compatibility` in `README.md`.

## Runtimes

- vLLM: `vllm/vllm-openai:<version>` on GPUs and `vllm/vllm-openai-cpu:<version>` on CPUs. On a T4, add `--dtype half`.
- A cache hit logs `Directly load AOT compilation`. A cache that loads but does not fit logs `Compiling model again due to a load failure`, and vLLM compiles as if there were none.
- vLLM 0.35 on CPU cannot load its own AOT artifact (`no attribute 'finalize_loading'`), with or without the kernel cache: that is not a bug here. Its inductor cache still cuts the engine start.
- vLLM runs DeepSeek V4.1 without `torch.compile`, so it logs no AOT compilation. A cold start logs `TileLang begins to compile kernel` for each TileLang kernel, and a start from the cache none.
- SGLang needs `TORCHINDUCTOR_CACHE_DIR` and `TRITON_CACHE_DIR` under the cache folder. `CUDA_CACHE_PATH` there too saved more than half of one cold start.
- KAI Scheduler GPU fractions work: two vLLM Pods at 0.45 GPU on one card both load the cache. Pods that share a GPU this way request no GPU resource.
- Without a GPU, a capture still runs when the runtime writes `torch_aot_compile/<hash>/rank_0_0/model` under `VLLM_CACHE_ROOT`; a fake folder is enough to test the flow.

## What to check in a run

1. The first Pod of a Deployment starts cold and captures. The `KernelCacheCapture` ends `Ready`, the image and its signature are in the registry, and the `KernelCache` becomes `Ready` on the nodes of its group.
2. The next Pod mounts the cache, the linker links it, and the runtime logs a hit. A `KernelCacheUsed` event on the Pod counts what the cache holds and what the runtime added. Look at the second: a library with as many new files as the cache holds did not find its cache, whatever the event is called.
3. A Pod on another GPU or CPU model does not load it, starts anyway, and captures its own. An event on the Pod says why nothing loaded.
4. Deleting a captured `KernelCache` deletes its image and signature by digest, and running Pods keep serving.
5. No `Reconciler error` lines in the controller and agent logs.

## Measuring

- Compare cold and warm starts with the model already on the node and read once, and with the node otherwise idle. Report created-to-Ready, the engine's init time and `torch.compile` time. CUDA graph capture is not cached.
- Read a Pod's CPU from its cgroup on the node (a `hostPath` Pod on `/sys/fs/cgroup`): the Pod-level `cpu.stat` includes exited children. The kubelet's stats summary refreshes only every 10–15 s.
- Read memory as `anon` in `memory.stat`. `memory.peak` includes page cache and reads close to the limit for any download.
- For serving latency, drive a steady request rate and compare TTFT and TPOT percentiles (p50, p90, p99) with and without the change, at more than one CPU limit.

## Registries

- `registry:2` answers a DELETE with 405 unless `REGISTRY_STORAGE_DELETE_ENABLED=true`. A DELETE by digest also drops the tags. `_catalog` keeps the empty repository afterwards; that is normal.
- The in-memory test registry of go-containerregistry keeps tags after a DELETE by digest, so tests check by digest.
- The OpenShift integrated registry refuses a DELETE by digest with 401: the controller deletes the ImageStreamTag instead.
