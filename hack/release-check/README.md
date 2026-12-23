# Runtime release check

Tests each new stable release of vLLM and SGLang with the kernel cache.
The workflow `.github/workflows/runtime-release-test.yml` runs it daily and on demand.
`runtime-caches.py` finds the caches that they brought in: see [Caches of new releases](#caches-of-new-releases).

## What it checks

- `check-vllm-source.py`: every vLLM environment variable and option that
  `pkg/kernelcache/identity/factors.go` lists still exists in the release, and so do the cache
  layout names that mcv parses and the `/health` route. Runs on a normal runner, no GPU.
- `check-vllm-hash.py`: asks the release itself which options change the hash of its compiled
  models. Each option in `serveOnlyFlags` (`pkg/kernelcache/identity/runtime.go`) must leave vLLM's
  config hash as it is, and each factor's `Default` in `factors.go` must be vLLM's default; otherwise
  the kernel cache would mount caches that vLLM ignores. It builds the configuration as `vllm serve`
  does, for `tiny-qwen3/`, so it needs vLLM installed but no GPU. An option with choices is tried
  with each of them, since one can resolve to the default. Its tokenizer has the `<think>` tokens
  that `--reasoning-parser deepseek_r1` looks for. `untested` marks an option whose values vLLM
  refuses for the model. The check fails when it finds no options or defaults in the code. Runs on
  a normal runner, once for each vLLM release. `check_vllm_hash_test.py` tests the check itself,
  without vLLM.
- `run-runtime-test.sh RUNTIME VERSION`: the path a pod takes with the kernel cache.
  1. Snapshot the empty cache with `mcv --snapshot`.
  2. Cold start of the runtime's own image with a tiny dummy-weights model
     (`tiny-qwen3/`, no Hugging Face download), and one request.
  3. `mcv --gpu-info`, `mcv --create --builder oci --delta-from-snapshot` into a local registry,
     `mcv --check-compat`, `mcv --extract`.
  4. Warm start from the extracted cache. vLLM must load the compiled graph
     ("Directly load ..." in its log). SGLang must not add Triton kernels.
  5. Writes `result.txt`, with the logs, to `$WORK`.

## Caches of new releases

Each release of LocalModelCache adds the kernel caches that new versions of vLLM and SGLang brought in to
the built-in ones, `runtimeCacheFolders` in `pkg/kernelcache/container.go`. The workflow
`.github/workflows/runtime-caches.yml` finds them. It installs the newest stable release of each runtime
and runs `runtime-caches.py`, which looks in the Python and C++ sources and the shared libraries of all its
packages for variables that can place a cache. It fails while one is neither built in nor in
`runtime-caches.json`, and prints the lines that name it.

It runs on each pull request that sets the version of a release (`deps.env`), weekly, and by hand. Locally:

```sh
uv venv -p 3.12 /tmp/sglang && VIRTUAL_ENV=/tmp/sglang uv pip install sglang
python3 -I hack/release-check/runtime-caches.py /tmp/sglang/lib/python3.12/site-packages .
```

It cannot tell whether a cache holds kernels, so whoever prepares the release decides on each one:

1. Read the lines that it prints. The cache is for `runtimeCacheFolders` when the library writes kernels
   there that it compiled on the node, and the runtime uses that library.
2. Try it, which needs no GPU when the library can compile for a named one: compile once, copy the folder
   as the kernel cache does (read-only, without `*.lock` files, with new file times), and load it as
   another user. The second start must be fast and write no new kernels.
3. When it works, add a line to `runtimeCacheFolders`, its folder to the list in
   `localmodelcache.runtimeCaches` (`charts/localmodelcache/templates/_helpers.tpl`), the library's prefix
   to `runtimeEnvPrefixes` in `pkg/kernelcache/identity/runtime.go`, and a row to the table in
   [Settings of the runtime](../../docs/kernel-cache.md#settings-of-the-runtime). Each workload then
   captures once more after the upgrade, so say so in `docs/upgrade.md`.
4. Otherwise add its variable to `leftAlone` in `runtime-caches.json`, with the reason.
5. Set `reviewed` there to the versions that you looked at. `TestRuntimeCachesAreReviewed` fails when
   the compatibility list in the main README names a newer one.

It misses a cache whose variable has neither `CACHE`, `_HOME` nor `_WORKSPACE_BASE` in its name, one
without a variable, and one in a package that only the image of a runtime has. A cache that it missed
shows up as a slow start. `kernelcache.runtimeCaches` adds it on a cluster until the next release.

## Setup

1. Add a runner with an NVIDIA GPU: a GitHub larger runner with a GPU, or a self-hosted
   runner. It needs Docker, the NVIDIA Container Toolkit (`docker run --gpus all` must work),
   room on disk for the runtime images, which are tens of GB, and a driver that supports the CUDA
   version of the images. vLLM 0.35.0 is built with CUDA 13.2, so the driver must support
   CUDA 13.2 or later (`nvidia-smi` shows it as "CUDA Version"). SGLang 1.0.1 needs CUDA 13.4. The workflow
   checks this first and stops with a clear message if the driver is too old.
2. Set the repository variable `GPU_RUNNER_LABEL` to the runner's label
   (Settings > Secrets and variables > Actions > Variables). Until it is set, the GPU job is
   skipped and only the source check runs.
3. Optional: secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN`, to avoid Docker Hub's pull
   limit for anonymous users. No Hugging Face token is needed.

## Running it

- Daily at 05:23 UTC. A release that a scheduled run already passed on the GPU is skipped.
- By hand: Actions > Runtime release test > Run workflow, with an optional version for each
  runtime. A run by hand always tests.
- Locally: `DEVICE=cpu hack/release-check/run-runtime-test.sh vllm 0.35.0` tests the CPU
  image of vLLM. Set `MCV` to a native mcv binary or build the image first with
  `docker build -f kernelcache/mcv/mcv.Dockerfile --target mcv-cuda -t localmodelcache-mcv:test .`.
  It needs a registry on `localhost:5000`.

To run `check-vllm-hash.py` on a machine without an NVIDIA driver, give vLLM's CUDA extension an
empty driver library to load:

```sh
uv venv -p 3.12 /tmp/vllm && VIRTUAL_ENV=/tmp/vllm uv pip install vllm==0.35.0
mkdir -p /tmp/stub && echo 'void stub(void){}' > /tmp/stub/s.c
gcc -shared -fPIC -o /tmp/stub/libcuda.so.1 /tmp/stub/s.c
LD_LIBRARY_PATH=/tmp/stub /tmp/vllm/bin/python -I hack/release-check/check-vllm-hash.py hack/release-check/tiny-qwen3 .
```

## Known results

- On CPU, vLLM 0.34.0 and 0.35.0 both fail to reload the AOT graph
  ("'function' object has no attribute 'finalize_loading'") and recompile. The CPU run warns
  about it. On GPU it fails the test.
