#!/usr/bin/env bash
# Measures the compose stack inside its own CPU and memory limits, at a fixed request rate:
# 1,000 signed-in people, each in their own company, nine reads for each write.
# RATE=1000 DURATION=20s scripts/load.sh
# Runs in its own compose project and removes it.
set -euo pipefail
cd "$(dirname "$0")/.."
export COMPOSE_PROJECT_NAME=basalgo-load BASALGO_PROXY_HOPS=1
work=$(mktemp -d)
trap 'docker compose down -v >/dev/null 2>&1; rm -rf "$work"' EXIT
rate=${RATE:-1000} duration=${DURATION:-20s}
psql() { docker compose exec -T postgres psql -U postgres -d basalgo -qAtv ON_ERROR_STOP=1 "$@"; }

GOBIN="$work" go install github.com/tsenart/vegeta/v12@v12.13.0

docker compose up -d
for _ in $(seq 60); do curl -fsS localhost:9090/readyz >/dev/null 2>&1 && break; sleep 0.5; done

# Tables as large as with 100,000 people, so that no query looks fast only because it is empty.
psql <<'SQL'
CREATE TEMP TABLE people AS SELECT n, gen_random_uuid() AS person, gen_random_uuid() AS tenant FROM generate_series(1, 100000) n;
INSERT INTO accounts.users (id, email) SELECT person, 'load' || n || '@example.com' FROM people;
INSERT INTO accounts.tenants (id, slug, name) SELECT tenant, 'load-' || n, 'Load' FROM people;
INSERT INTO accounts.members (tenant_id, user_id, role) SELECT tenant, person, 'owner' FROM people;
INSERT INTO accounts.sessions (token_hash, user_id, device, expires_at)
  SELECT sha256(convert_to('LOAD' || lpad(n::text, 22, '0'), 'UTF8')), person, 'load', now() + interval '1 day' FROM people;
INSERT INTO pings.pings (id, tenant_id, message, processed_at)
  SELECT ('00000000-0000-0000-0000-' || lpad(n::text, 12, '0'))::uuid, tenant, 'load', now() FROM people;
ANALYZE;
SQL

echo '{"message":"load"}' >"$work/body"
awk -v body="$work/body" 'BEGIN {
  for (i = 0; i < 10000; i++) {
    n = 1 + (i * 97) % 1000
    url = "http://localhost:8080/v1/companies/load-" n "/pings"
    if (i % 10) printf "GET %s/00000000-0000-0000-0000-%012d\n", url, n; else print "POST " url
    printf "Cookie: session=LOAD%022d\nX-Forwarded-For: 10.0.%d.%d\n", n, n / 250, n % 250
    if (i % 10 == 0) print "@" body
    print ""
  }
}' >"$work/targets"

"$work/vegeta" attack -targets "$work/targets" -rate "$rate" -duration "$duration" -timeout 6s >"$work/results" &
attack=$!
sleep 8
docker stats --no-stream --format 'table {{.Name}}\t{{.CPUPerc}}\t{{.MemUsage}}'
wait "$attack"
"$work/vegeta" report "$work/results"
echo "jobs still queued: $(psql -c "SELECT count(*) FROM river.river_job WHERE state <> 'completed'")"
