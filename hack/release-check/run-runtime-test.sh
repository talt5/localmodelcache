#!/usr/bin/env bash
# Copyright 2026 The LocalModelCache Authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Runs one release of a runtime through the kernel cache the way the capture sidecar and a
# later Pod do: a cold start compiles into an empty cache, mcv packs what it compiled into an
# image and pushes it to a local registry, mcv extracts it into a new directory, and a warm
# start reads it. It fails when any step fails or the warm start does not use the cache.
#
#   run-runtime-test.sh RUNTIME VERSION
#
# RUNTIME is vllm or sglang. Environment:
#   DEVICE       gpu (default) or cpu. cpu runs vLLM's CPU image and mcv with --no-gpu.
#   MCV          command that runs mcv, given flags with host paths (default: docker run of
#                MCV_IMAGE that mounts WORK at the same path).
#   MCV_IMAGE    mcv image for the default MCV (default localmodelcache-mcv:test).
#   REGISTRY     registry mcv pushes to (default localhost:5000), without TLS.
#   WORK         working directory (default ./release-check-work/RUNTIME-VERSION).
#   TIMEOUT      seconds to wait for each start (default 1200).
set -euo pipefail

RUNTIME=${1:?runtime: vllm or sglang}
VERSION=${2:?version, such as 0.35.0}
DEVICE=${DEVICE:-gpu}
REGISTRY=${REGISTRY:-localhost:5000}
MCV_IMAGE=${MCV_IMAGE:-localmodelcache-mcv:test}
TIMEOUT=${TIMEOUT:-1200}
HERE=$(cd "$(dirname "$0")" && pwd)
WORK=$(mkdir -p "${WORK:-release-check-work/$RUNTIME-$VERSION}" && cd "${WORK:-release-check-work/$RUNTIME-$VERSION}" && pwd)
PORT=18000
NAME="release-check-$RUNTIME"
GPU_ARGS=()
MCV_GPU_FLAGS=()
if [ "$DEVICE" = gpu ]; then
  GPU_ARGS=(--gpus all)
else
  MCV_GPU_FLAGS=(--no-gpu)
fi
if [ -z "${MCV:-}" ]; then
  MCV="docker run --rm --user 0 --network host ${GPU_ARGS[*]} -e MCV_REGISTRY_INSECURE=true -v $WORK:$WORK $MCV_IMAGE"
fi
export MCV_REGISTRY_INSECURE=true

case "$RUNTIME/$DEVICE" in
  vllm/gpu) IMAGE="vllm/vllm-openai:v$VERSION" ;;
  vllm/cpu) IMAGE="vllm/vllm-openai-cpu:v$VERSION" ;;
  sglang/gpu) IMAGE="lmsysorg/sglang:v$VERSION" ;;
  *) echo "unsupported runtime/device: $RUNTIME/$DEVICE" >&2; exit 2 ;;
esac
TARGET="$REGISTRY/release-check/$RUNTIME:v$VERSION-$DEVICE"

log() { echo "::group::$*" 2>/dev/null; echo "== $*"; }
endlog() { echo "::endgroup::"; }
fail() { echo "::error::$RUNTIME $VERSION: $*"; echo "FAIL: $*" >> "$WORK/result.txt"; exit 1; }
note() { echo "$*" | tee -a "$WORK/result.txt"; }

# The runtime command. Both keep their compile caches under the mounted /cache.
runtime_args() {
  local cache=$1
  local common=(-v "$HERE/tiny-qwen3:/models/tiny:ro" -v "$cache:/cache" -e HF_HUB_OFFLINE=1
    -e TORCHINDUCTOR_CACHE_DIR=/cache/torch_compile_cache/inductor -e TRITON_CACHE_DIR=/cache/triton
    -e CUDA_CACHE_PATH=/cache/nv)
  if [ "$RUNTIME" = vllm ]; then
    local dtype=float16
    [ "$DEVICE" = cpu ] && dtype=bfloat16
    printf '%s\n' "${common[@]}" -e VLLM_CACHE_ROOT=/cache -e VLLM_CPU_KVCACHE_SPACE=1 "$IMAGE" \
      /models/tiny --load-format dummy --skip-tokenizer-init --max-model-len 512 \
      --dtype "$dtype" --max-num-seqs 4 --gpu-memory-utilization 0.5 --port "$PORT"
  else
    printf '%s\n' "${common[@]}" "$IMAGE" python3 -m sglang.launch_server \
      --model-path /models/tiny --load-format dummy --skip-tokenizer-init \
      --context-length 512 --dtype float16 --enable-torch-compile --torch-compile-max-bs 4 \
      --mem-fraction-static 0.5 --host 127.0.0.1 --port "$PORT"
  fi
}

# start CACHE_DIR LOG: starts the runtime, waits for /health, sends one request, stops it.
start() {
  local cache=$1 logfile=$2 args started now
  mapfile -t args < <(runtime_args "$cache")
  docker rm -f "$NAME" >/dev/null 2>&1 || true
  if [ "$DEVICE" = cpu ]; then args=(-e VLLM_TARGET_DEVICE=cpu "${args[@]}"); fi
  started=$(date +%s)
  # --gpu-memory-utilization is not a flag of vLLM's CPU build in every release.
  if [ "$DEVICE" = cpu ]; then
    local filtered=() skip=0
    for a in "${args[@]}"; do
      if [ $skip = 1 ]; then skip=0; continue; fi
      if [ "$a" = --gpu-memory-utilization ]; then skip=1; continue; fi
      filtered+=("$a")
    done
    args=("${filtered[@]}")
  fi
  docker run -d --name "$NAME" --network host --shm-size 2g "${GPU_ARGS[@]}" "${args[@]}" >/dev/null
  while :; do
    if curl -sf "http://127.0.0.1:$PORT/health" >/dev/null; then break; fi
    if [ "$(docker inspect -f '{{.State.Running}}' "$NAME")" != true ]; then
      docker logs "$NAME" > "$logfile" 2>&1; docker rm -f "$NAME" >/dev/null
      fail "the runtime exited before it was ready, see $(basename "$logfile")"
    fi
    now=$(date +%s)
    if (( now - started > TIMEOUT )); then
      docker logs "$NAME" > "$logfile" 2>&1; docker rm -f "$NAME" >/dev/null
      fail "the runtime was not ready after ${TIMEOUT}s, see $(basename "$logfile")"
    fi
    sleep 5
  done
  READY_SECONDS=$(( $(date +%s) - started ))
  local body
  if [ "$RUNTIME" = vllm ]; then
    body=$(curl -sf "http://127.0.0.1:$PORT/v1/completions" -H 'content-type: application/json' \
      -d '{"model":"/models/tiny","prompt":[5,6,7,8],"max_tokens":4}') || body=""
  else
    body=$(curl -sf "http://127.0.0.1:$PORT/generate" -H 'content-type: application/json' \
      -d '{"input_ids":[5,6,7,8],"sampling_params":{"max_new_tokens":4}}') || body=""
  fi
  docker logs "$NAME" > "$logfile" 2>&1
  docker rm -f "$NAME" >/dev/null
  [ -n "$body" ] || fail "the runtime did not answer a request, see $(basename "$logfile")"
}

rm -rf "$WORK/cold" "$WORK/warm" "$WORK/result.txt"
mkdir -p "$WORK/cold" "$WORK/warm"
chmod 0777 "$WORK/cold" "$WORK/warm"
note "$RUNTIME $VERSION on $DEVICE ($IMAGE)"

log "pull $IMAGE"; docker pull -q "$IMAGE"; endlog

log "mcv snapshot of the empty cache"
$MCV --snapshot --dir "$WORK/cold" --snapshot-file "$WORK/snapshot.json" || fail "mcv --snapshot failed"
endlog

log "cold start"
start "$WORK/cold" "$WORK/cold.log"
note "cold start ready in ${READY_SECONDS}s"
endlog

if [ "$DEVICE" = gpu ]; then
  log "mcv gpu info"; $MCV --gpu-info || fail "mcv --gpu-info failed"; endlog
fi

log "mcv create and push $TARGET"
$MCV --create --builder oci --image "$TARGET" --dir "$WORK/cold" --result "$WORK/create-result.json" \
  --delta-from-snapshot --snapshot-file "$WORK/snapshot.json" "${MCV_GPU_FLAGS[@]}" \
  || fail "mcv --create found no cache it could pack, or could not push it (exit $?)"
cat "$WORK/create-result.json"; echo
endlog

if [ "$DEVICE" = gpu ]; then
  log "mcv check-compat"
  $MCV --check-compat --image "$TARGET" || fail "mcv --check-compat says the cache does not fit this GPU"
  endlog
fi

log "mcv extract"
$MCV --extract --image "$TARGET" --dir "$WORK/warm" "${MCV_GPU_FLAGS[@]}" || fail "mcv --extract failed"
find "$WORK/warm" -maxdepth 3 -type d | sed -n 1,20p
endlog

log "warm start from the extracted cache"
start "$WORK/warm" "$WORK/warm.log"
note "warm start ready in ${READY_SECONDS}s"
endlog

if [ "$RUNTIME" = vllm ]; then
  if grep -q 'Directly load' "$WORK/warm.log"; then
    note "warm start loaded the compiled model from the cache"
  elif grep -q 'Compiling model again due to a load failure' "$WORK/warm.log"; then
    reason=$(grep -m1 'Compiling model again due to a load failure' "$WORK/warm.log" | sed 's/.*reason: //')
    # vLLM's CPU build cannot reload its own AOT artifact (seen on 0.34.0 and 0.35.0).
    if [ "$DEVICE" = cpu ]; then note "warning: vLLM compiled again on CPU: $reason"
    else fail "vLLM compiled the model again instead of loading the cache: $reason"; fi
  else
    fail "the warm start logs show no cache load"
  fi
else
  # SGLang does not log a cache hit: Triton and Inductor read their caches silently. Require
  # that the warm start wrote no new Triton kernels, which it would if it compiled again.
  new=$(comm -13 <(cd "$WORK/cold/triton" 2>/dev/null && find . -type f | sort) \
                 <(cd "$WORK/warm/triton" 2>/dev/null && find . -type f | sort) | wc -l)
  [ -d "$WORK/warm/triton" ] || fail "the extracted cache has no triton directory"
  if [ "$new" -gt 0 ]; then fail "the warm start compiled $new new Triton files"; fi
  note "warm start compiled no new Triton kernels"
fi
note "PASS"
