#!/usr/bin/env bash
# Shows which local test clusters run, so that a machine with little memory runs one at a time.
# Read-only: it starts and stops nothing.
set -u

echo "== OpenShift Local (CRC)"
if command -v crc >/dev/null 2>&1; then
  # crc stop with KUBECONFIG set strips its entries from that file, so never pass it to crc.
  (unset KUBECONFIG; crc status 2>&1 | grep -E 'CRC VM|OpenShift' || echo "crc: no status")
else
  echo "crc: not installed"
fi

echo "== Docker"
if docker info >/dev/null 2>&1; then
  echo "Docker: running"
  echo "containers: $(docker ps -aq | wc -l | tr -d ' ') (running: $(docker ps -q | wc -l | tr -d ' '))"
  docker ps -a --format '  {{.Names}}  {{.Status}}'
  # kind labels its node containers, so no kind binary is needed to find its clusters.
  clusters=$(docker ps -a --filter label=io.x-k8s.kind.cluster --format '{{.Label "io.x-k8s.kind.cluster"}}' | sort -u | tr '\n' ' ')
  echo "kind clusters: ${clusters:-none}"
else
  echo "Docker: not running"
fi
