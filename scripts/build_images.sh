#!/usr/bin/env bash
# Builds both images from this copy of the code and hands them to the K3S on this machine, so that
# nothing has to be published. Needs Docker:
#   scripts/build_images.sh 1.0.0
# IMPORT replaces the command that receives them, for a K3S somewhere else.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# = 1 ] || { sed -n '2,5p' "$0" >&2; exit 2; }
version=$1
postgres=$(sed -n 's/.*basalgo-postgres, newTag: "\(.*\)"}/\1/p' deploy/base/kustomization.yaml)
images=("ghcr.io/chetto1983/basalgo:$version" "ghcr.io/chetto1983/basalgo-postgres:$postgres")
docker build --build-arg VERSION="$version" -t "${images[0]}" .
docker build -t "${images[1]}" deploy/postgres
docker save "${images[@]}" | ${IMPORT:-sudo k3s ctr images import -}
