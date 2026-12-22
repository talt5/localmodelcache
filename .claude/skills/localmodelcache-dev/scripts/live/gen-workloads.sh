#!/bin/bash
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

# Writes the workload of one case of the live test suite (references/live-tests.md) to stdout.
#   gen-workloads.sh fp8|fp8-today|bf16|sgl|pp3|tp2|dp2|ray2|ray3
# Environment: VLLM_IMAGE, SGLANG_IMAGE, and FP8_NODE, SGL_NODE, BF16_NODE, the nodes that hold
# those models in /mnt/models. The LeaderWorkerSets go wherever the scheduler puts them, one GPU
# per Pod. The Ray cases need the Secret ray-token with a key token in the namespace team.
set -e
VLLM=${VLLM_IMAGE:-vllm/vllm-openai:v0.35.0}
SGLANG=${SGLANG_IMAGE:-lmsysorg/sglang:v1.0.0}
FP8_NODE=${FP8_NODE:-lmc-gpu-a}; SGL_NODE=${SGL_NODE:-lmc-gpu-b}; BF16_NODE=${BF16_NODE:-lmc-gpu-c}
probe='readinessProbe: {httpGet: {path: /health, port: 8000}, periodSeconds: 5, failureThreshold: 600}'
ann() { cat <<A
      annotations:
        local.cache.ai/kernelcache-supported: "true"
        local.cache.ai/kernelcache-model-uri: hf://Qwen/$1
A
}
vols='        volumes:
          - {name: models, hostPath: {path: /mnt/models, type: Directory}}
          - {name: dshm, emptyDir: {medium: Memory, sizeLimit: 4Gi}}'
mounts='            volumeMounts: [{name: models, mountPath: /models, readOnly: true}, {name: dshm, mountPath: /dev/shm}]'
deploy() { # name node model image command env
cat <<D
apiVersion: apps/v1
kind: Deployment
metadata: {name: $1, namespace: team}
spec:
  replicas: 1
  strategy: {type: Recreate}
  selector: {matchLabels: {app: $1}}
  template:
    metadata:
      labels: {app: $1}
$(ann $3)
    spec:
      nodeSelector: {kubernetes.io/hostname: $2}
      containers:
        - name: runtime
          image: $4
          command: [sh, -c, "$5"]
          env: [{name: HF_HUB_OFFLINE, value: "1"}$6]
          ports: [{containerPort: 8000}]
          $probe
          resources: {limits: {nvidia.com/gpu: "1"}}
          volumeMounts: [{name: models, mountPath: /models, readOnly: true}, {name: dshm, mountPath: /dev/shm}]
      volumes:
        - {name: models, hostPath: {path: /mnt/models, type: Directory}}
        - {name: dshm, emptyDir: {medium: Memory, sizeLimit: 4Gi}}
D
}
lws() { # name size leadercmd workercmd model extraenv
cat <<L
apiVersion: leaderworkerset.x-k8s.io/v1
kind: LeaderWorkerSet
metadata: {name: $1, namespace: team}
spec:
  replicas: 1
  leaderWorkerTemplate:
    size: $2
    restartPolicy: RecreateGroupOnPodRestart
    leaderTemplate:
      metadata:
$(ann $5 | sed 's/^/  /')
      spec:
        containers:
          - name: vllm
            image: $VLLM
            command: [sh, -c, "$3"]
            env: [{name: HF_HUB_OFFLINE, value: "1"}$6]
            ports: [{containerPort: 8000}]
            $probe
            resources: {limits: {nvidia.com/gpu: "1"}}
$mounts
$vols
    workerTemplate:
      metadata:
$(ann $5 | sed 's/^/  /')
      spec:
        containers:
          - name: vllm
            image: $VLLM
            command: [sh, -c, "$4"]
            env: [{name: HF_HUB_OFFLINE, value: "1"}$6]
            resources: {limits: {nvidia.com/gpu: "1"}}
$mounts
$vols
L
}
M4=/models/Qwen3-4B
COMMON="--max-model-len 4096 --gpu-memory-utilization 0.85"
NN='--nnodes $(LWS_GROUP_SIZE) --node-rank $(LWS_WORKER_INDEX) --master-addr $(LWS_LEADER_ADDRESS)'
RAYENV=', {name: RAY_AUTH_TOKEN, valueFrom: {secretKeyRef: {name: ray-token, key: token}}}'
RAYPIP='pip install -q ray==2.61.0 && '
# vLLM's DP across nodes needs urllib3 2, and some images ship 1.26 (it reads port 0 as no port).
URLLIB3="pip install -q 'urllib3>=2' && "
case $1 in
  fp8) deploy fp8 $FP8_NODE Qwen3-14B-FP8 $VLLM "vllm serve /models/Qwen3-14B-FP8 $COMMON" ;;
  fp8-today) deploy fp8-today $FP8_NODE Qwen3-14B-FP8 $VLLM "vllm serve /models/Qwen3-14B-FP8 $COMMON" \
    ', {name: CUDA_CACHE_PATH, value: /tmp/x/nv}, {name: TRITON_HOME, value: /tmp/x/triton}, {name: TORCHINDUCTOR_CACHE_DIR, value: /tmp/x/inductor}, {name: FLASHINFER_WORKSPACE_BASE, value: /tmp/x/fi}, {name: TILELANG_CACHE_DIR, value: /tmp/x/tl}, {name: CUTE_DSL_CACHE_DIR, value: /tmp/x/cute}, {name: CUDA_TILE_CACHE_DIR, value: /tmp/x/cutile}, {name: FLASH_ATTENTION_CUTE_DSL_CACHE_DIR, value: /tmp/x/fa4}, {name: HUMMING_CACHE_DIR, value: /tmp/x/humming}, {name: TRTLLM_DG_CACHE_DIR, value: /tmp/x/trtllm}, {name: B12X_COMPILE_CACHE_DIR, value: /tmp/x/b12x}, {name: QUACK_CACHE_DIR, value: /tmp/x/quack}, {name: MINFER_FMHA_CACHE_DIR, value: /tmp/x/minfer}, {name: MM_SPARSE_ATTN_AOT_CACHE, value: /tmp/x/mmsparse}, {name: SGLANG_JIT_CACHE_DIR, value: /tmp/x/sgljit}, {name: SGLANG_CACHE_DIR, value: /tmp/x/sgl}' ;;
  bf16) deploy bf16 $BF16_NODE Qwen3-4B $VLLM "vllm serve $M4 $COMMON" ;;
  sgl) deploy sgl $SGL_NODE Qwen3-4B $SGLANG "python3 -m sglang.launch_server --model-path $M4 --host 0.0.0.0 --port 8000 --context-length 4096 --mem-fraction-static 0.8" ;;
  pp3) lws pp3 3 "vllm serve $M4 $COMMON --pipeline-parallel-size 3 $NN --port 8000" "vllm serve $M4 $COMMON --pipeline-parallel-size 3 $NN --headless" Qwen3-4B ;;
  tp2) lws tp2 2 "vllm serve $M4 $COMMON --tensor-parallel-size 2 $NN --port 8000" "vllm serve $M4 $COMMON --tensor-parallel-size 2 $NN --headless" Qwen3-4B ;;
  dp2) lws dp2 2 "${URLLIB3}vllm serve $M4 $COMMON --data-parallel-size 2 --data-parallel-size-local 1 --data-parallel-address \`hostname -i\` --data-parallel-rpc-port 13345 --api-server-count 1 --port 8000" \
       "${URLLIB3}vllm serve $M4 $COMMON --headless --data-parallel-size 2 --data-parallel-size-local 1 --data-parallel-start-rank 1 --data-parallel-address \`getent hosts \$(LWS_LEADER_ADDRESS) | cut -d' ' -f1\` --data-parallel-rpc-port 13345" Qwen3-4B ;;
  ray2) lws ray2 2 "${RAYPIP}ray start --head --port=6379 && vllm serve $M4 $COMMON --tensor-parallel-size 2 --distributed-executor-backend ray --port 8000" \
       "${RAYPIP}ray start --address=\$(LWS_LEADER_ADDRESS):6379 --block" Qwen3-4B "$RAYENV" ;;
  ray3) lws ray3 3 "${RAYPIP}ray start --head --port=6379 && vllm serve $M4 $COMMON --pipeline-parallel-size 3 --distributed-executor-backend ray --port 8000" \
       "${RAYPIP}ray start --address=\$(LWS_LEADER_ADDRESS):6379 --block" Qwen3-4B "$RAYENV" ;;
  *) echo "unknown case $1" >&2; exit 1 ;;
esac
