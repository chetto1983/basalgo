#!/usr/bin/env bash
# Drives the real image as a person would: signs in with the code from the email, creates a
# company and works in it. Then proves that the API and the worker are independent: a request
# is accepted while the worker is down, and completes once it is back. Both must stop cleanly.
# Needs the image from `docker compose build`. Runs in its own compose project and removes it.
set -euo pipefail
cd "$(dirname "$0")/.."
export COMPOSE_PROJECT_NAME=basalgo-smoke
work=$(mktemp -d)
trap 'status=$?; ((status == 0)) || docker compose logs --tail 30; docker compose down -v >/dev/null 2>&1; rm -rf "$work"' EXIT

fail() { echo "$1" >&2; exit 1; }
ready() {
  for _ in $(seq 60); do curl -fsS -m 2 "localhost:$1/readyz" >/dev/null 2>&1 && return; sleep 0.5; done
  fail "port $1 never became ready"
}
as() { local who=$1; shift; curl -sS -b "$work/$who" -c "$work/$who" "$@"; }
status() { as "$@" -o /dev/null -w '%{http_code}'; }

sign_in() {
  local who=$1 code=""
  as "$who" -o /dev/null localhost:8080/login -d "email=$who@example.com"
  for _ in $(seq 40); do
    code=$(curl -fsS "localhost:8025/api/v1/search?query=to:$who@example.com" |
      sed -n 's/.*"Subject":"\([0-9]\{4\}\) \([0-9]\{4\}\) is your.*/\1\2/p')
    [ -n "$code" ] && break
    sleep 0.25
  done
  [ -n "$code" ] || fail "no email reached $who"
  [ "$(status "$who" localhost:8080/login/code -d "code=$code")" = 303 ] || fail "$who could not sign in"
}

docker compose up -d
ready 9090
ready 9091

sign_in anna
sign_in bruno
[ "$(status anna localhost:8080/companies -d name=Acme)" = 303 ] || fail "no company created"
pings=localhost:8080/v1/companies/acme/pings
processed() { as anna -f "$pings/$1" | grep -q '"processed_at":"'; }

docker compose stop -t 30 worker
id=$(as anna -f "$pings" -d '{"message":"smoke"}' | sed 's/.*"id":"\([^"]*\)".*/\1/')
[ "$(status bruno "$pings/$id")" = 404 ] || fail "another person reads the company's data"
sleep 2
if processed "$id"; then fail "a job ran while the worker was stopped"; fi

# The company's data leaves as a ZIP that opens, with the row above in it.
as anna -f -o "$work/export.zip" -X POST localhost:8080/c/acme/export
python3 -c 'import json, sys, zipfile; assert json.load(zipfile.ZipFile(sys.argv[1]).open("pings/pings.json"))[0]["message"] == "smoke"' \
  "$work/export.zip" || fail "the export lacks the company's data"
[ "$(status bruno -X POST localhost:8080/c/acme/export)" = 404 ] || fail "another person exports the company"

docker compose start worker
for _ in $(seq 40); do processed "$id" && break; sleep 0.5; done
processed "$id" || fail "the worker never ran the job"

# Without Redis nobody new can sign in, but those who are in keep working.
docker compose stop redis
[ "$(status anna "$pings/$id")" = 200 ] || fail "an outage of Redis stopped the product"
[ "$(status carla localhost:8080/login -d email=carla@example.com)" = 503 ] || fail "codes are sent without limits"

docker compose stop -t 30 api worker
for service in api worker; do
  code=$(docker inspect -f '{{.State.ExitCode}}' "$(docker compose ps -aq "$service")")
  [ "$code" = 0 ] || fail "$service exited with $code"
done
echo "smoke: ok"
