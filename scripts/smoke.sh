#!/usr/bin/env bash
# Proves on the real image that the API and the worker are independent processes: a request
# is accepted while the worker is down, and completes once it is back. Then both must stop
# cleanly. Needs the image from `docker compose build`. Runs in its own compose project and removes it.
set -euo pipefail
cd "$(dirname "$0")/.."
export COMPOSE_PROJECT_NAME=basalgo-smoke
trap 'status=$?; ((status == 0)) || docker compose logs --tail 30; docker compose down -v >/dev/null 2>&1' EXIT

ready() {
  for _ in $(seq 60); do curl -fsS -m 2 "localhost:$1/readyz" >/dev/null 2>&1 && return; sleep 0.5; done
  echo "port $1 never became ready" >&2
  return 1
}
processed() { curl -fsS "localhost:8080/v1/pings/$1" | grep -q '"processed_at":"'; }

docker compose up -d
ready 9090
ready 9091

docker compose stop -t 30 worker
id=$(curl -fsS localhost:8080/v1/pings -d '{"message":"smoke"}' | sed 's/.*"id":"\([^"]*\)".*/\1/')
sleep 2
if processed "$id"; then echo "a job ran while the worker was stopped" >&2; exit 1; fi

docker compose start worker
for _ in $(seq 40); do processed "$id" && break; sleep 0.5; done
processed "$id" || { echo "the worker never ran the job" >&2; exit 1; }

docker compose stop -t 30 api worker
for service in api worker; do
  code=$(docker inspect -f '{{.State.ExitCode}}' "$(docker compose ps -aq "$service")")
  [ "$code" = 0 ] || { echo "$service exited with $code" >&2; exit 1; }
done
echo "smoke: ok"
