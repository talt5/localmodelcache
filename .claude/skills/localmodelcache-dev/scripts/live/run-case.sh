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

# Runs one case of the live test suite (references/live-tests.md): a cold start and its captures,
# then a warm start from the caches, and logs what to check to $OUT/<case>.log.
#   run-case.sh <case> <Pods in the group, 1 for a Deployment>
# Environment: OUT (default /root/out), KEEP=1 keeps the workload, WANT_KC is the number of
# KernelCaches to wait for (default: one per Pod; 1 for Ray groups of 3 or more).
HERE=$(cd "$(dirname "$0")" && pwd)
C=$1; N=${2:-1}
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
K="k3s kubectl -n team"
OUT=${OUT:-/root/out}; mkdir -p "$OUT"; exec >> "$OUT/$C.log" 2>&1
ts() { date -u +%H:%M:%S; }
pods() { $K get pods -l "$SEL" -o name; }
if [ "$N" = 1 ]; then SEL="app=$C"; else SEL="leaderworkerset.sigs.k8s.io/name=$C"; fi
wait_ready() { # waits for N Running pods whose runtime (leader) is Ready
  for _ in $(seq 1 240); do
    ready=$($K get pods -l "$SEL" -o json | jq '[.items[] | select(.metadata.deletionTimestamp==null) | select(.status.phase=="Running")] | length')
    lr=$($K get pods -l "$SEL" -o json | jq -r '[.items[] | select(.metadata.deletionTimestamp==null) | select((.metadata.labels["leaderworkerset.sigs.k8s.io/worker-index"] // "0")=="0") | .status.conditions[]? | select(.type=="Ready") | .status] | first // "False"')
    [ "$ready" -ge "$N" ] && [ "$lr" = True ] && return 0
    sleep 5
  done; echo "$(ts) TIMEOUT waiting ready"; return 1; }
report() { # $1 phase
  echo "== $(ts) $1"
  for p in $(pods); do
    $K get $p -o json | jq -r '"\(.metadata.name) node=\(.spec.nodeName) created=\(.metadata.creationTimestamp) ready=\([.status.conditions[]?|select(.type=="Ready")|.lastTransitionTime]|first) linker=\([.status.initContainerStatuses[]?|select(.name=="kernel-cache-linker")|.state.terminated.message]|first) uses=\(.metadata.annotations["local.cache.ai/kernelcache-usage"] // "-")"'
    $K get $p -o json | jq -r '.metadata as $m | (.status.conditions[]?|select(.type=="Ready")|.lastTransitionTime) as $r | "  created->ready s: \(($r|fromdate) - ($m.creationTimestamp|fromdate))"' 2>/dev/null
    $K get $p -o json | jq -c '[.spec.containers[0].env[]?|select(.name|test("CACHE|TRITON_HOME|WORKSPACE"))|"\(.name)=\(.value)"]'
    $K logs $p -c ${CTR:-$( $K get $p -o jsonpath='{.spec.containers[0].name}')} 2>/dev/null | grep -E 'Directly load AOT|Compiling model again|init engine|torch.compile takes|DeepGEMM|deep_gemm|warmup|Warmup|autotun|Loading weights took|Model loading took|Graph capturing finished|ready|compiled|Capture cuda graph' | grep -v -i 'GET /health' | tail -14 | cut -c1-260
    $K exec "$p" -c "$($K get "$p" -o jsonpath='{.spec.containers[0].name}')" -- sh -c 'R=${VLLM_CACHE_ROOT:-/var/cache/vllm}; echo "  cache $R:"; du -sh $R/* $R/.[a-z]* 2>/dev/null | sed "s/^/    /"; for s in /var/run/gkm/kernel-cache/*/io.vllm.cache; do [ -d $s ] && echo "  image $s:" && du -sh $s/* 2>/dev/null | sed "s/^/    /"; done; find $R/triton $R/flashinfer $R/sglang -maxdepth 3 -type d 2>/dev/null | head -12 | sed "s/^/    dir /"' 2>/dev/null
  done
  $K get kernelcachecaptures -o wide 2>/dev/null | grep -i "^$C-kcc" ; $K get kernelcaches 2>/dev/null | grep -i "^$C-kcc"
  $K get events --field-selector reason=KernelCacheIgnored -o custom-columns=O:.involvedObject.name,M:.message --no-headers 2>/dev/null | grep "$C" | tail -3
}
echo "### $(ts) case $C size $N"
bash "$HERE/gen-workloads.sh" $C | k3s kubectl apply -f -
wait_ready; report cold-ready
# wait for the captures of every place
for _ in $(seq 1 120); do
  done_n=$($K get kernelcachecaptures -o json | jq --arg c "$C" '[.items[] | select(.metadata.name|startswith($c+"-kcc-")) | select(.status.phase=="Complete" or .status.phase=="Failed" or .status.phase=="Unchanged")] | length')
  kc=$($K get kernelcaches -o json | jq --arg c "$C" '[.items[] | select(.metadata.name|startswith($c+"-kcc-")) | select(.status.state=="Ready")] | length')
  [ "$done_n" -ge "${WANT_KC:-$N}" ] && [ "$kc" -ge "${WANT_KC:-$N}" ] && break
  sleep 5
done
echo "== $(ts) captures"; $K get kernelcachecaptures -o custom-columns=N:.metadata.name,P:.status.phase,R:.status.runtimeResult --no-headers | grep "^$C-kcc"
$K get kernelcachecaptures -o json | jq -r --arg c "$C" '.items[]|select(.metadata.name|startswith($c+"-kcc-"))|"\(.metadata.name) \(.status.conditions // [] | map(.reason+": "+(.message//"")) | join("; "))"' | cut -c1-300
sleep 20
# warm start: recreate the Pods (LWS recreates the group when its leader goes)
if [ "$N" = 1 ]; then $K delete pod -l "$SEL" --wait=false; else $K delete pod -l "$SEL,leaderworkerset.sigs.k8s.io/worker-index=0" --wait=false; fi
sleep 15; wait_ready; sleep 45; report warm-ready
for _ in 1 2 3 4 5 6; do $K get kernelcachecaptures -o custom-columns=N:.metadata.name,P:.status.phase --no-headers | grep "^$C-kcc" | grep -qv Complete || break; sleep 5; done
echo "== $(ts) inference"; P=$($K get pods -l "$SEL" -o name | head -1)
cat > /tmp/inf.py <<'PY'
import urllib.request, json
m = json.load(urllib.request.urlopen("http://localhost:8000/v1/models"))["data"][0]["id"]
req = urllib.request.Request("http://localhost:8000/v1/completions", data=json.dumps({"model": m, "prompt": "The capital of France is", "max_tokens": 5}).encode(), headers={"Content-Type": "application/json"})
print(json.load(urllib.request.urlopen(req))["choices"][0]["text"])
PY
$K exec -i ${P} -- python3 - < /tmp/inf.py 2>&1 | tail -2
[ -n "$KEEP" ] || { bash "$HERE/gen-workloads.sh" $C | k3s kubectl delete -f - --wait=true; }
echo "### $(ts) END $C"
