#!/usr/bin/env bash
# Brings the cluster that kubectl points at to a version, for example:
#   scripts/deploy.sh production 1.4.0
# The old version serves until the new one is migrated and ready. When this fails, it still does.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# = 2 ] || { sed -n '2,3p' "$0" >&2; exit 2; }
target=deploy/$1 version=$2
if grep -n FILL_IN "$target"/secrets/*; then echo "fill these in first" >&2; exit 1; fi
ns=$(sed -n 's/^namespace: //p' "$target/kustomization.yaml")
k() { kubectl -n "$ns" "$@"; }

sed -i "s/newTag: .*}/newTag: \"$version\"}/" "$target/kustomization.yaml"
[ ! -e "$target/traefik.yaml" ] || kubectl apply -f "$target/traefik.yaml"
k delete job migrate --ignore-not-found
kubectl apply -k "$target" -l after!=migrate
k rollout status statefulset/postgres --timeout 5m
k wait --for=condition=complete job/migrate --timeout 10m || { k logs job/migrate --tail 20; exit 1; }
kubectl apply -k "$target"
k rollout status deployment/redis deployment/api deployment/worker --timeout 5m
echo "deployed $version"
