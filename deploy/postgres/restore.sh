#!/bin/sh
# Runs in the Job of scripts/restore.sh, with Postgres stopped. $MOMENT is UTC, such as
# 2027-01-31T14:05:00Z, or empty for the last change archived.
set -eu
backup=LATEST
if [ -n "$MOMENT" ]; then
  # The last full copy that was finished before it. These times sort as text.
  backup=$(wal-g backup-list --detail --json | tr '{' '\n' |
    sed -n 's/.*"backup_name":"\([^"]*\)".*"finish_time":"\([^".]*\).*/\2 \1/p' | sort |
    awk -v moment="${MOMENT%Z}" '$1 < moment {name = $2} END {print name}')
  [ -n "$backup" ] || { echo "no full copy is older than $MOMENT" >&2; exit 1; }
fi
echo "fetching $backup"
new=$PGDATA.fetched
rm -rf "$new"
mkdir -m 700 "$new"
wal-g backup-fetch "$new" "$backup"
# The copy still has the target of an earlier restore, if there was one.
sed -i '/^recovery_target/d' "$new/postgresql.auto.conf"
if [ -n "$MOMENT" ]; then
  # While it starts, Postgres does not know yet what a Z is.
  printf "recovery_target_time = '%s+00'\nrecovery_target_action = 'promote'\n" "${MOMENT%Z}" >>"$new/postgresql.auto.conf"
fi
touch "$new/recovery.signal"
# Only now, with the copy complete, is the present data moved.
if [ -d "$PGDATA" ]; then mv "$PGDATA" "$PGDATA.replaced-$(date -u +%Y%m%dT%H%M%S)"; fi
mv "$new" "$PGDATA"
