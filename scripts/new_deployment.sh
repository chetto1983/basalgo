#!/usr/bin/env bash
# Creates deploy/<name>, with random database passwords, for one K3S cluster:
#   scripts/new_deployment.sh production app.example.com ops@example.com
# The email address receives Let's Encrypt notices and alerts. Git ignores the new directory,
# because it holds passwords: keep a copy of it in a password manager.
set -euo pipefail
cd "$(dirname "$0")/.."
[ $# = 3 ] || { sed -n '2,3p' "$0" >&2; exit 2; }
name=$1 host=$2 email=$3
[[ $name =~ ^[a-z][a-z0-9-]*$ && $name != base && $name != example && $name != postgres && $name != monitoring && $name != e2e ]] || { echo "choose another name" >&2; exit 2; }
target=deploy/$name
[ ! -e "$target" ] || { echo "$target already exists" >&2; exit 1; }

umask 077
cp -r deploy/example "$target"
mkdir "$target/secrets"
sed -i "s/HOST/$host/" "$target/ingress.yaml"
sed -i "s/ACME_EMAIL/$email/" "$target/traefik.yaml"
mv "$target/alertmanager.yml" "$target/secrets/"
sed -i "s/HOST/$host/; s/OPERATOR_EMAIL/$email/" "$target/secrets/alertmanager.yml"

password() { od -An -N24 -tx1 /dev/urandom | tr -d ' \n'; }
super=$(password) migrate=$(password) app=$(password)
url() { echo "postgres://$1:$2@postgres:5432/basalgo?sslmode=disable"; }
cat >"$target/secrets/app.env" <<EOF
BASALGO_DB_URL=$(url basalgo_app "$app")
# To sell plans, add the BASALGO_STRIPE_* variables from the README here.
EOF
cat >"$target/secrets/api.env" <<EOF
BASALGO_PUBLIC_URL=https://$host
EOF
cat >"$target/secrets/worker.env" <<EOF
# For example smtp://user:password@smtp.example.com:587
BASALGO_SMTP_URL=FILL_IN
BASALGO_MAIL_FROM=FILL_IN
EOF
cat >"$target/secrets/migrate.env" <<EOF
BASALGO_DB_BOOTSTRAP_URL=$(url postgres "$super")
BASALGO_DB_MIGRATE_URL=$(url basalgo_migrate "$migrate")
EOF
cat >"$target/secrets/postgres.env" <<EOF
POSTGRES_PASSWORD=$super
EOF
cat >"$target/secrets/backup.env" <<EOF
# Any S3-compatible storage outside this cluster, and better at another provider.
WALG_S3_PREFIX=s3://FILL_IN/basalgo
AWS_ENDPOINT=FILL_IN
AWS_REGION=FILL_IN
AWS_ACCESS_KEY_ID=FILL_IN
AWS_SECRET_ACCESS_KEY=FILL_IN
AWS_S3_FORCE_PATH_STYLE=true
EOF
echo "Created $target. Replace every FILL_IN in $target/secrets, then: scripts/deploy.sh $name <version>"
