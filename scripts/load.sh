#!/usr/bin/env bash
# Measures the compose stack inside its own CPU and memory limits, at a fixed request rate:
# nine reads for each write. RATE=1000 DURATION=20s scripts/load.sh
# Runs in its own compose project and removes it.
set -euo pipefail
cd "$(dirname "$0")/.."
export COMPOSE_PROJECT_NAME=basalgo-load
work=$(mktemp -d)
trap 'docker compose down -v >/dev/null 2>&1; rm -rf "$work"' EXIT
rate=${RATE:-1000} duration=${DURATION:-20s}


GOBIN="$work" go install github.com/tsenart/vegeta/v12@v12.13.0

docker compose up -d
for _ in $(seq 60); do curl -fsS localhost:9090/readyz >/dev/null 2>&1 && break; sleep 0.5; done

echo '{"message":"load"}' >"$work/body"
for _ in $(seq 100); do
  id=$(curl -fsS localhost:8080/v1/pings -d @"$work/body" | sed 's/.*"id":"\([^"]*\)".*/\1/')
  for _ in 1 2 3 4 5 6 7 8 9; do echo "GET http://localhost:8080/v1/pings/$id"; done
  printf 'POST http://localhost:8080/v1/pings\n@%s\n' "$work/body"
done >"$work/targets"

"$work/vegeta" attack -targets "$work/targets" -rate "$rate" -duration "$duration" -timeout 6s >"$work/results" &
attack=$!
sleep 8
docker stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}'
wait "$attack"
"$work/vegeta" report "$work/results"
echo "jobs still queued: $(docker compose exec -T postgres psql -U postgres -d basalgo -Atc \
  "SELECT count(*) FROM river.river_job WHERE state <> 'completed'")"
