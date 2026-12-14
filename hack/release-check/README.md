# Runtime release check

Tests each new stable release of vLLM and SGLang with the kernel cache.
The workflow `.github/workflows/runtime-release-test.yml` runs it daily and on demand.

## What it checks

- `check-vllm-source.py`: every vLLM environment variable and option that
  `pkg/kernelcache/identity/factors.go` lists still exists in the release, and so do the cache
  layout names that mcv parses and the `/health` route. Runs on a normal runner, no GPU.
- `run-runtime-test.sh RUNTIME VERSION`: the path a pod takes with the kernel cache.
  1. Snapshot the empty cache with `mcv --snapshot`.
  2. Cold start of the runtime's own image with a tiny dummy-weights model
     (`tiny-qwen3/`, no Hugging Face download), and one request.
  3. `mcv --gpu-info`, `mcv --create --builder oci --delta-from-snapshot` into a local registry,
     `mcv --check-compat`, `mcv --extract`.
  4. Warm start from the extracted cache. vLLM must load the compiled graph
     ("Directly load ..." in its log). SGLang must not add Triton kernels.
  5. Writes `result.txt`, with the logs, to `$WORK`.

## Setup

1. Add a runner with an NVIDIA GPU: a GitHub larger runner with a GPU, or a self-hosted
   runner. It needs Docker, the NVIDIA Container Toolkit (`docker run --gpus all` must work),
   room on disk for the runtime images, which are tens of GB, and a driver that supports the CUDA
   version of the images. vLLM 0.35.0 is built with CUDA 13.2, so the driver must support
   CUDA 13.2 or later (`nvidia-smi` shows it as "CUDA Version"). SGLang 1.0.0 needs CUDA 13.0. The workflow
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

## Known results

- vLLM 0.35.0 removed `VLLM_ENABLE_PREGRAD_PASSES`. `factors.go` keeps it for older releases,
  and `REMOVED_UPSTREAM` in `check-vllm-source.py` lets the check pass without it.
- On CPU, vLLM 0.34.0 and 0.35.0 both fail to reload the AOT graph
  ("'function' object has no attribute 'finalize_loading'") and recompile. The CPU run warns
  about it. On GPU it fails the test.
