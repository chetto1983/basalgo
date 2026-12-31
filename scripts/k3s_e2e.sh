#!/usr/bin/env bash
# Installs the product on a disposable K3S as deploy/README.md says, then proves what the
# manifests promise: HTTPS, the visitor's real address, closed ports between pods, a release and
# a dead pod under load without a failed request, alerts by email, and a restore to a chosen moment
# and onto an empty disk. Needs kubectl pointing at that cluster, with both images in it:
# basalgo under the tag "test", basalgo-postgres under the one in deploy/base.
#   HTTPS=127.0.0.1:443 HTTP=127.0.0.1:80 scripts/k3s_e2e.sh
set -euo pipefail
cd "$(dirname "$0")/.."
https=${HTTPS:-127.0.0.1:443} http=${HTTP:-127.0.0.1:80}
name=e2e-$$ host=app.example.com
export NO_PROXY="${NO_PROXY:-},$host" no_proxy="${no_proxy:-},$host"
work=$(mktemp -d)
k() { kubectl -n basalgo "$@"; }
finish() {
  status=$?
  ((status == 0)) || { k get pods; k logs -l 'app in (api,worker,migrate,postgres)' --tail 8 --prefix; } >&2
  rm -rf "$work" "deploy/$name" "deploy/$name-tunnel"
}
trap finish EXIT
fail() { echo "FAILED: $1" >&2; exit 1; }
step() { echo "== $1 (${SECONDS}s)"; }

GOBIN="$work" go install github.com/tsenart/vegeta/v12@v12.13.0
c() { curl -sk --connect-to "$host:443:$https" --connect-to "$host:80:$http" -m 10 -b "$work/cookies" -c "$work/cookies" "$@"; }
status() { c "$@" -o /dev/null -w '%{http_code}'; }
sql() { k exec postgres-0 -- psql -U postgres -d basalgo -qAt -v ON_ERROR_STOP=1 -c "$1"; }
# Closes the current WAL file, which otherwise takes up to a minute, and waits until it is stored.
archive() {
  local file
  file=$(sql "SELECT pg_walfile_name(pg_switch_wal())")
  for _ in $(seq 60); do
    [[ $(sql "SELECT coalesce(last_archived_wal, '') FROM pg_stat_archiver") < $file ]] || return 0
    sleep 0.5
  done
  fail "$file was not archived"
}

step "install"
kubectl apply -f deploy/e2e/services.yaml >/dev/null
kubectl -n outside wait --for=condition=ready pod --all --timeout 120s >/dev/null
bash scripts/new_deployment.sh "$name" "$host" ops@example.com >/dev/null
# No public name here, so no Let's Encrypt: Traefik answers with its own certificate.
sed -i 's/router.tls.certresolver: .*/router.tls: "true"/' "deploy/$name/ingress.yaml"
cp deploy/e2e/{backup.env,worker.env,alertmanager.yml} "deploy/$name/secrets/"
echo BASALGO_DEMO_ENABLED=true >>"deploy/$name/secrets/app.env"
bash scripts/deploy.sh "$name" test >"$work/deploy.log" || { cat "$work/deploy.log"; fail "the first deploy"; }
k rollout status daemonset/node deployment/prometheus deployment/alertmanager deployment/kube-state --timeout 120s >/dev/null
restarts=$(k get pods -o jsonpath='{.items[*].status.containerStatuses[*].restartCount}' | tr ' ' '+')
[ "$((restarts))" = 0 ] || fail "pods restarted during the install"

step "a person signs in over HTTPS"
# K3s replaces Traefik some time after our settings arrive. Until then the old one answers, over
# HTTPS too: only the redirect tells them apart.
served() { [ "$(status "http://$host/login")" = 301 ] && [ "$(status "https://$host/login")" = 200 ]; }
for _ in $(seq 120); do served && break; sleep 0.5; done
served || fail "no page over HTTPS, or plain HTTP is not redirected"
[ "$(status "https://$host/login" -d email=anna@example.com -H 'X-Forwarded-For: 6.6.6.6')" = 303 ] || fail "no code requested"
seen=$(k exec deploy/redis -- redis-cli --scan)
if grep -qE '6\.6\.6\.6|10\.42\.' <<<"$seen"; then fail "the limits do not count the visitor's address: $seen"; fi
code=""
for _ in $(seq 40); do
  code=$(kubectl -n outside exec mail -- wget -qO- 'http://127.0.0.1:8025/api/v1/search?query=to:anna@example.com' |
    sed -n 's/.*"Subject":"\([0-9]\{4\}\) \([0-9]\{4\}\) is your.*/\1\2/p')
  [ -n "$code" ] && break
  sleep 0.25
done
[ "$(status "https://$host/login/code" -d "code=$code")" = 303 ] || fail "the code from the email was refused"
[ "$(status "https://$host/companies" -d name=Acme)" = 303 ] || fail "no company created"

step "closed doors"
reach() { k exec deploy/redis -- timeout 3 nc -z "$1" "$2" 2>/dev/null; }
if reach postgres 5432; then fail "Redis reaches Postgres"; fi
if kubectl -n outside exec mail -- timeout 3 nc -z postgres.basalgo 5432 2>/dev/null; then fail "another namespace reaches Postgres"; fi
kubectl -n outside exec mail -- timeout 3 nc -z s3 3900 || fail "nc cannot tell an open port"

step "the way in through a tunnel"
# There is no Cloudflare here. A shell with the tunnel's label and network rules stands in for
# cloudflared, which passes on the headers that Cloudflare sends and adds none about addresses.
bash scripts/new_deployment.sh "$name-tunnel" "$host" ops@example.com tunnel >/dev/null
k delete job migrate >/dev/null # a Job cannot be changed, not even to try
kubectl apply -k "deploy/$name-tunnel" --dry-run=server >/dev/null || fail "the manifests with a tunnel"
k create secret generic tunnel --from-literal TUNNEL_TOKEN=none >/dev/null
k apply -k deploy/tunnel >/dev/null
k patch deployment tunnel --type json -p "[
  {op: replace, path: /spec/template/spec/containers/0/image, value: $(k get deployment redis -o jsonpath='{.spec.template.spec.containers[0].image}')},
  {op: replace, path: /spec/template/spec/containers/0/args, value: [sleep, infinity]},
  {op: remove, path: /spec/template/spec/containers/0/readinessProbe}]" >/dev/null
k rollout status deployment/tunnel --timeout 60s >/dev/null
visit() { k exec deploy/tunnel -- timeout 5 wget -qO- --header 'X-Forwarded-For: 6.6.6.6, 203.0.113.9' "$@"; }
for _ in $(seq 20); do visit http://api/login >/dev/null 2>&1 && break; sleep 0.5; done
# This wget sends the form again at every redirect, until it is refused: what counts is the address.
visit --post-data email=bruno@example.com http://api/login >/dev/null 2>&1 || true
seen=$(k exec deploy/redis -- redis-cli --scan)
grep -qF 203.0.113.9 <<<"$seen" && ! grep -qF 6.6.6.6 <<<"$seen" || fail "the limits do not count the address Cloudflare saw: $seen"
for door in postgres:5432 s3.outside:3900 kubernetes.default:443; do
  if k exec deploy/tunnel -- timeout 3 nc -z "${door%:*}" "${door#*:}" 2>/dev/null; then fail "the tunnel reaches $door"; fi
done
k delete -k deploy/tunnel >/dev/null
k delete secret tunnel >/dev/null

step "a release and a dead pod under load"
sql "CREATE TEMP TABLE people AS SELECT n, gen_random_uuid() AS person, gen_random_uuid() AS tenant FROM generate_series(1, 100) n;
  INSERT INTO accounts.users (id, email) SELECT person, 'load' || n || '@example.com' FROM people;
  INSERT INTO accounts.tenants (id, slug, name) SELECT tenant, 'load-' || n, 'Load' FROM people;
  INSERT INTO accounts.members (tenant_id, user_id, role) SELECT tenant, person, 'owner' FROM people;
  INSERT INTO accounts.sessions (token_hash, user_id, device, expires_at)
    SELECT sha256(convert_to('LOAD' || lpad(n::text, 22, '0'), 'UTF8')), person, 'load', now() + interval '1 day' FROM people"
echo '{"message":"load"}' >"$work/body"
for n in $(seq 100); do
  printf 'POST https://%s/v1/companies/load-%d/pings\nCookie: __Host-session=LOAD%022d\n@%s\n\n' "$host" "$n" "$n" "$work/body"
done >"$work/targets"
# The autoscaler adds the second copy some seconds after the install.
k wait --for=jsonpath='{.status.readyReplicas}'=2 deployment/api --timeout 60s >/dev/null
"$work/vegeta" attack -targets "$work/targets" -rate 100 -duration 30s -timeout 10s -insecure \
  -connect-to "$host:443:$https" >"$work/results" &
attack=$!
sleep 2
k rollout restart deployment/api deployment/worker >/dev/null
k rollout status deployment/api deployment/worker --timeout 60s >/dev/null
k delete "$(k get pods -l app=api -o name | head -1)" >/dev/null
k delete "$(k get pods -l app=worker -o name | head -1)" --grace-period 0 --force >/dev/null 2>&1
wait "$attack"
"$work/vegeta" report "$work/results" | tee "$work/report"
grep -qE '^Success .* 100\.00%' "$work/report" || fail "requests were lost"
[ "$(sql 'SELECT count(*) FROM pings.pings')" = 3000 ] || fail "an accepted write is missing"
for _ in $(seq 60); do left=$(sql 'SELECT count(*) FROM pings.pings WHERE processed_at IS NULL'); [ "$left" = 0 ] && break; sleep 1; done
[ "$left" = 0 ] || fail "$left jobs were lost"

step "backup"
k create job --from=cronjob/backup backup-now >/dev/null
k wait --for=condition=complete job/backup-now --timeout 90s >/dev/null || { k logs job/backup-now; fail "backup"; }
sql "CREATE TABLE marks (name text); INSERT INTO marks VALUES ('kept')"
sleep 2; moment=$(date -u +%Y-%m-%dT%H:%M:%SZ); sleep 2
sql "DELETE FROM marks; INSERT INTO marks VALUES ('mistake')"
archive

step "alerts"
ask() { k exec deploy/prometheus -- promtool query instant http://localhost:9090 "$1"; }
for _ in $(seq 60); do [ -z "$(ask 'up == 0')" ] && [ -n "$(ask 'jobs_oldest_waiting_seconds')" ] && break; sleep 1; done
[ -z "$(ask 'up == 0')" ] || fail "not measured: $(ask 'up == 0')"
# A rule about a metric that does not exist never fires. The certificate here is not a real one.
for metric in $(grep -vE '^ *(what|do):|traefik' deploy/monitoring/rules.yml | grep -oE '\b(kube|http|jobs?|wal|node)_[a-z_]+' | sort -u); do
  for _ in $(seq 20); do found=$(ask "$metric"); [ -n "$found" ] && break; sleep 1; done
  [ -n "$found" ] || fail "the rules name $metric, which nobody exports"
done
# The disk of this machine may well be full.
reasonless='ALERTS{alertstate="firing",alertname!~"Heartbeat|DiskFilling"}'
[ -z "$(ask "$reasonless")" ] || fail "alerts without a reason: $(ask "$reasonless")"
k scale deployment/worker --replicas 0 >/dev/null
subjects() { kubectl -n outside exec mail -- wget -qO- 'http://127.0.0.1:8025/api/v1/search?query=to:ops@example.com' | grep -oE '"Subject":"[^"]*"' || true; }
for _ in $(seq 100); do subjects | grep -q '"WorkerDown on' && break; sleep 2; done
subjects | grep -q '"WorkerDown on' || fail "no email about the stopped worker"
k scale deployment/worker --replicas 1 >/dev/null

step "restore to $moment"
bash scripts/restore.sh "$name" "$moment" >"$work/restore.log" 2>&1 || { cat "$work/restore.log"; fail "restore"; }
[ "$(sql 'SELECT name FROM marks')" = kept ] || fail "the data is not the one of that moment"
[ "$(sql 'SELECT count(*) FROM pings.pings')" = 3000 ] || fail "earlier data is missing"
for _ in $(seq 20); do [ "$(status "https://$host/c/acme")" = 200 ] && break; sleep 0.5; done
[ "$(status "https://$host/c/acme")" = 200 ] || fail "the product does not work after the restore"

step "restore of everything archived, on an empty disk"
sql "INSERT INTO marks VALUES ('later')"
archive
k delete statefulset postgres --wait >/dev/null
k delete job backup-now restore >/dev/null # their pods hold the disk
k delete pvc data-postgres-0 --wait >/dev/null
bash scripts/deploy.sh "$name" test >"$work/deploy.log" 2>&1 || { cat "$work/deploy.log"; fail "deploy on the empty disk"; }
bash scripts/restore.sh "$name" >"$work/restore.log" 2>&1 || { cat "$work/restore.log"; fail "restore"; }
[ "$(sql 'SELECT string_agg(name, $$,$$ ORDER BY name) FROM marks')" = kept,later ] || fail "the last changes are missing"
echo "k3s e2e: ok in ${SECONDS}s"
