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

# Installs the charts of a checkout with the images built from it, a KernelCacheNodeGroup of the
# GPU nodes (label local.cache.ai/node=worker), the namespace team and Ray's token.
#   install.sh <checkout> <registry host:port> <tag>
# The images are <registry>/lmc/localmodelcache-{controller,node-agent,kernelcache-agent}:<tag> and
# <registry>/lmc/localmodelcache-mcv:<tag>-minimal, pushed over plain HTTP.
set -x
SRC=$1; REG=$2; TAG=$3; R=$REG/lmc
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml
k3s kubectl -n cert-manager wait --for=condition=Available deploy --all --timeout=300s
cd "$SRC" || exit 1
helm upgrade -i localmodelcache-crd charts/localmodelcache-crd -n localmodelcache --create-namespace --wait
cat > /tmp/lmc-values.yaml <<V
localmodelcache:
  localmodel:
    controller: {image: $R/localmodelcache-controller, tag: "$TAG"}
  localmodelnode:
    controller: {image: $R/localmodelcache-node-agent, tag: "$TAG"}
  kernelcachenode:
    controller: {image: $R/localmodelcache-kernelcache-agent, tag: "$TAG"}
  kernelcache:
    enabled: true
    defaultNodeGroup: gpu
    mcvImage: $R/localmodelcache-mcv
    mcvTag: "$TAG-minimal"
    registry: {endpoint: "$REG", insecure: true, auth: {type: none}}
V
helm upgrade -i localmodelcache charts/localmodelcache -n localmodelcache -f /tmp/lmc-values.yaml --wait --timeout 10m
k3s kubectl apply -f - <<Y
apiVersion: local.cache.ai/v1alpha1
kind: KernelCacheNodeGroup
metadata: {name: gpu}
spec:
  nodeSelector: {local.cache.ai/node: worker}
---
apiVersion: v1
kind: Namespace
metadata: {name: team}
Y
k3s kubectl -n team create secret generic ray-token --from-literal=token="$(head -c 24 /dev/urandom | base64 | tr -dc a-zA-Z0-9)" 2>/dev/null
k3s kubectl -n localmodelcache get pods -o wide
k3s kubectl -n localmodelcache get pods -o jsonpath='{range .items[*]}{.metadata.name} {.spec.containers[0].image}{"\n"}{end}'
