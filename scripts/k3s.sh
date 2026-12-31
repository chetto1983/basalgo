#!/usr/bin/env bash
# Starts a K3S in Docker, in a container named basalgo-k3s, and runs scripts/k3s_e2e.sh on it.
# Needs the image from `docker compose build`, and ports 6443, 18080 and 18443. The cluster stays
# up, to look at it with KUBECONFIG=.k3s.yaml. Remove the container before running this again.
set -euo pipefail
cd "$(dirname "$0")/.."
export KUBECONFIG=$PWD/.k3s.yaml

postgres=$(sed -n 's/.*basalgo-postgres, newTag: "\(.*\)"}/\1/p' deploy/base/kustomization.yaml)
docker build -t "ghcr.io/chetto1983/basalgo-postgres:$postgres" deploy/postgres
docker tag basalgo:local ghcr.io/chetto1983/basalgo:test

docker run -d --name basalgo-k3s --privileged --tmpfs /run --tmpfs /var/run \
  -p 127.0.0.1:6443:6443 -p 127.0.0.1:18080:80 -p 127.0.0.1:18443:443 \
  rancher/k3s:v1.37.4-k3s1 server --tls-san 127.0.0.1
(umask 077 && touch .k3s.yaml)
for _ in $(seq 60); do
  docker exec basalgo-k3s cat /etc/rancher/k3s/k3s.yaml >.k3s.yaml 2>/dev/null &&
    kubectl -n kube-system get deployment traefik >/dev/null 2>&1 && break
  sleep 2
done
kubectl -n kube-system rollout status deployment/traefik --timeout 3m
kubectl -n kube-system rollout status deployment/metrics-server --timeout 3m
docker save "ghcr.io/chetto1983/basalgo-postgres:$postgres" ghcr.io/chetto1983/basalgo:test |
  docker exec -i basalgo-k3s ctr -n k8s.io images import -
HTTPS=127.0.0.1:18443 HTTP=127.0.0.1:18080 bash scripts/k3s_e2e.sh
