# Run it on K3S

One small server is enough. At rest everything together took 1.1 GB of memory: 200 MB for what
is here, alerts included, and the rest for K3S itself.

**This has one Postgres on one disk.** If that machine dies the product stops until you restore
the backup on another, and the last minute of changes is lost. When that is not acceptable, use
a managed Postgres or [CloudNativePG](https://cloudnative-pg.io) and change the URLs.

## Before the first time

1. A server with a recent [K3S](https://docs.k3s.io/quick-start), with its own Traefik, and a
   disk with room for twice the database.
2. A name such as `app.example.com` that points to the server, and ports 80 and 443 open. If
   they cannot be opened, see [Behind a NAT](#behind-a-nat).
3. A mail server with a user, and S3-compatible storage at another provider.
4. The images. Pushing the tags `v1.0.0` and `postgres-19.0-1` makes GitHub build them. In a
   fork, change `ghcr.io/chetto1983` in `deploy/base` and `deploy/example`. To publish nothing,
   build them on the server with Docker: `scripts/build_images.sh 1.0.0`, before every deploy.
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

## Behind a NAT

At home, or on any line without a public address, nobody can reach ports 80 and 443. First ask
the provider for a public IPv4 address: with one, everything above works as it is. Otherwise a
[Cloudflare Tunnel](https://developers.cloudflare.com/tunnel/) connects from the inside out, for
free, and no port is opened.

**Cloudflare decrypts everything:** pages, session cookies and API keys pass through it in clear.
That is fine for a trial. With real customers, name it among those who process their data, or do
without it.

1. Install K3S without Traefik, which would have nothing to do:

   ```sh
   curl -sfL https://get.k3s.io |
     INSTALL_K3S_VERSION=v1.37.4+k3s1 INSTALL_K3S_EXEC="--disable traefik --disable servicelb" sh -
   mkdir -p ~/.kube && sudo k3s kubectl config view --raw >~/.kube/config && chmod 600 ~/.kube/config
   export KUBECONFIG=~/.kube/config # in ~/.profile too
   ```

2. Add the domain to Cloudflare and move its name servers there. If the domain already receives
   email, check that its MX and TXT records were copied before you switch.
3. In Cloudflare's dashboard, under Networking > Tunnels, create a tunnel. Choose Docker and copy
   only the token, the long text after `--token`.
4. Add a route to it, of type "Published application": hostname `app.example.com`, service
   `http://api.basalgo:80`. No path.
5. Under SSL/TLS > Edge Certificates turn on "Always Use HTTPS". Leave Bot Fight Mode off: it
   would stop Stripe's webhooks and the programs that use the API.
6. Install with one more word, then fill in `secrets/tunnel.env` with the others:

   ```sh
   scripts/new_deployment.sh trial app.example.com you@example.com tunnel
   # Replace every FILL_IN in deploy/trial/secrets
   scripts/build_images.sh 0.1.0-trial
   scripts/deploy.sh trial 0.1.0-trial
   kubectl -n basalgo rollout status deployment/tunnel
   kubectl -n basalgo create job --from=cronjob/backup backup-first
   ```

Rate limits count the address that Cloudflare saw, which visitors cannot invent, because only
the tunnel can reach the API. The tunnel in turn reaches the API and Cloudflare, not the
database or the network around the server, whatever the dashboard says.

At home the line and the power fail too, and then no alert can leave. The outside service under
[Alerts](#alerts) is what tells you.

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
waits for the email. For the tunnel, a stand-in with its label checks the address that the limits
count and the doors that must stay closed. CI runs it at every push.

It does not cover a connection to Cloudflare, a certificate from Let's Encrypt, more than one node, ARM servers, a database
of many gigabytes, or a real mail or storage provider.
