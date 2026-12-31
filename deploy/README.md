# Run it on K3S

One small server is enough. At rest everything together took 1.1 GB of memory: 200 MB for what
is here, alerts included, and the rest for K3S itself.

**This has one Postgres on one disk.** If that machine dies the product stops until you restore
the backup on another, and the last minute of changes is lost. When that is not acceptable, use
a managed Postgres or [CloudNativePG](https://cloudnative-pg.io) and change the URLs.

## Before the first time

1. A server with a recent [K3S](https://docs.k3s.io/quick-start), with its own Traefik, and a
   disk with room for twice the database.
2. A name such as `app.example.com` that points to the server, and ports 80 and 443 open.
3. A mail server with a user, and S3-compatible storage at another provider.
4. The images. Pushing the tags `v1.0.0` and `postgres-19.0-1` makes GitHub build them. In a
   fork, change `ghcr.io/chetto1983` in `deploy/base` and `deploy/example`.
5. `kubectl` on your computer, pointing at the cluster.

## Install

```sh
scripts/new_deployment.sh production app.example.com you@example.com
# Replace every FILL_IN in deploy/production/secrets
scripts/deploy.sh production 1.0.0
kubectl -n basalgo create job --from=cronjob/backup backup-first
```

Git ignores `deploy/production`, because it holds the passwords. Keep a copy in a password
manager: after a disaster you need it to read the backup. The certificate comes from Let's
Encrypt within a minute of the first visit.

## Update

`scripts/deploy.sh production 1.1.0` migrates the database, then replaces the copies one at a
time. If the migration fails, the old version keeps serving. To go back, deploy the previous
version: migrations are not undone, and each must leave the previous release working.

The database image has its own version in `base/kustomization.yaml`. Changing it restarts
Postgres, and for some seconds the product answers with errors.

## Restore

Postgres sends its changes to storage at least once a minute, and a full copy every night at
2:15 UTC. Seven full copies are kept, so you can go back to any moment of about a week.

```sh
scripts/restore.sh production                        # the last minute stored
scripts/restore.sh production 2027-01-31T14:05:00Z   # before a mistake, in UTC
```

The product is down meanwhile. The data it replaces stays on the disk, in a directory ending in
`.replaced-<date>`: delete it once you are sure. On a new server install first, with the saved
`deploy/production`, then restore.

Try it on another server before you need it, and again every few months. A backup nobody has
restored is a hope.

## Alerts

[rules.yml](monitoring/rules.yml) lists what sends an email, and each email says what to do.
Nothing on the server can report that the whole server is gone. For that, put the address of a
service such as healthchecks.io at the end of `secrets/alertmanager.yml`.

Prometheus has no public page:
`kubectl -n basalgo port-forward service/prometheus 9090`, then http://localhost:9090.

## What was tried

`make k3s` installs all this on a K3S in Docker. It signs in over HTTPS, replaces every pod and
kills two during 3,000 writes, restores to a moment and onto an empty disk, stops the worker and
waits for the email. CI runs it at every push.

It does not cover a certificate from Let's Encrypt, more than one node, ARM servers, a database
of many gigabytes, or a real mail or storage provider.
