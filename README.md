# Basalgo

A SaaS boilerplate in Go, built to serve many users from very little hardware. One image,
14 MB to download, runs three commands: `api`, `worker` and `migrate`. It needs Postgres, Redis
and an SMTP server.

**What works:** sign-in with a passkey, a code sent by email, or Google, Microsoft and any
other OpenID Connect provider, companies with owners, admins and members, invitations, a
record of activity, plans with limits and subscriptions through Stripe, export and deletion of
a company's data, an area for those who run the product, a public API with keys, signed webhooks
and its own documentation, isolation between companies enforced by Postgres, and
[K3S](deploy/README.md) with HTTPS, backups, restore and alerts, also behind a NAT. **What does not exist:** SAML,
SCIM and file uploads. Nobody outside the project has reviewed its security.

## Try it

You need Docker.

```sh
make up
make down
```

Open http://localhost:8080 and sign in with any address. The email arrives at
http://localhost:8025, not in a real inbox. To try the API, create a key on the company's page and
follow http://localhost:8080/developers.

If port 5432 is taken, set `BASALGO_POSTGRES_PORT`.

## Add a feature

A feature is a module: one directory under `internal/modules` with its routes, its jobs and
its migrations, plus one line in [modules.go](internal/modules/modules.go). Copy
[pings](internal/modules/pings), then delete it.

- **Its data is its own.** Each module has a Postgres schema with its own migration numbers,
  so adding or removing one never renumbers another.
- **Its code is its own.** A module cannot import another module, and the platform cannot
  import a module: a test fails the build. What one needs from another is an interface,
  filled in `modules.go`. That is what lets a module move to its own service later.
- **Its routes say who may call them:** `Public`, `SignedIn`, `Member`, `Admin` or `Owner`. A
  route that does not say stops the start. From `Member` on, the path contains `{company}`.
- **Its tables carry `tenant_id` and a row-level security policy.** Tests read the module list
  and fail when a table has no protection or an outsider reaches a route. The export and the
  deletion of a company find those tables by themselves, so there is nothing to register. Index
  `tenant_id`, and let references between such tables cascade.
- **It describes its part of the API** in `openapi.json`. A test fails when a route under `/v1/`
  is missing there. `webhooks.Publish` tells customers' programs about an event, in the
  transaction of the change, and `idempotency.Write` makes a write safe to repeat.
- **What it keeps elsewhere, it deletes in `Forget`,** as billing does with Stripe's customer.
- **It scales by process.** API and worker replicas carry all enabled modules.

## How it works

- **Isolation has two locks.** The HTTP layer checks the session and the role before a handler
  runs, and answers 404 to outsiders. Below it, `auth.InTx` tells Postgres who is asking, and
  row-level security hides every other company's rows even from a wrong query. Jobs name their
  company with `auth.Scope`.
- **Each company has a record of who did what.** `audit.Record` writes it in the transaction of
  the change. Owners and admins read it. The application can add to it, but Postgres refuses to
  let it change or delete a line.
- **The plan is a row of ours.** Stripe's webhooks only say that something changed: a job then
  asks Stripe how things are, so events that arrive twice, late or out of order do no harm. If
  one is lost, the worker asks again a day after the period ends. While Stripe is down nobody
  can buy, and everything else works. Plans and their limits are in
  [billing.go](internal/modules/billing/billing.go), prices are in Stripe.
- **A company can leave with its data.** An owner downloads a ZIP with one JSON file for each
  table. Rows stream from Postgres to the browser, one export at a time for each API process.
  Whoever deletes a company has 14 days to change their mind. Then the worker deletes its rows in
  every module and its customer at Stripe. On K3S backups keep a copy for about 7 more days. A person
  deletes their own account at once, unless a company would be left without an owner.
- **Programs use the same routes as people.** An API key belongs to one company, has a role and
  works only under `/v1/`. The database keeps its hash. All the keys of a company share 1,200
  requests a minute.
- **Webhooks cannot reach the inside.** The worker checks the address it connects to after the
  name is resolved, follows no redirect and refuses every address that is not public. Messages
  are signed as [Standard Webhooks](https://www.standardwebhooks.com) says, tried 8 times in
  about 28 hours, and have workers of their own, so a slow receiver delays no email. The
  secrets that sign them are in clear in the database, because every message needs them.
- **Operators look, and leave a trace.** Addresses in `BASALGO_OPERATORS` see the list of
  companies at `/operator`. To enter one they write a reason, and can read it for an hour.
  Postgres refuses their writes, and the company sees who came and why in its activity. Whoever
  reads an operator's inbox can sign in as them, so protect it well.
- **There are no passwords.** A code has 8 digits, works once, for 10 minutes and 5 tries, and
  only in the browser that asked for it. The database keeps hashes of codes and session tokens.
  The queue keeps each email, code included, for about a day after it is sent.
- **A passkey needs the device and its owner.** Every use asks for a fingerprint, face or PIN.
  The database holds only public keys. Adding one sends an email, and the code by email always
  remains as the way back in. Passkeys belong to the host in `BASALGO_PUBLIC_URL`: if it
  changes, people add them again.
- **Outside accounts are recognised by issuer and subject, never by email.** The first time, an
  address the provider does not vouch for is confirmed with a code. Without that, anyone who
  runs a Microsoft tenant could write your address in it and enter as you.
- **Redis only counts.** It holds rate limits. When it is down, people who are signed in keep
  working without limits, and new sign-ins stop with a 503.
- **Pages are HTML from Go.** The only script is the one that passkeys need, and the
  security policy refuses any that this server did not send. Without it, everything else works.
- **API and worker are separate processes.** The API writes a row and its job in one
  transaction, so neither exists without the other. The worker runs the job. Each can stop,
  restart or scale alone. The queue is [River](https://riverqueue.com), on Postgres.
- **Jobs run at least once.** Write them so that a second run does no harm.
- **Overload is refused, not queued.** Each API process works on 96 requests at once. Others
  wait up to 250 ms and then get a 503 with `Retry-After`. Bodies stop at 64 KiB and requests
  at 5 seconds, unless a route sets its own `Timeout`.
- **The app role owns nothing.** `basalgo_migrate` owns the tables, `basalgo_app` gets only
  what each migration grants. A process started with a role that bypasses row-level security
  refuses to run.
- **Migrations run first, on their own.** The API and the worker refuse an older schema and
  accept a newer one, so each migration must leave the previous release working.
- **Shutdown loses nothing accepted.** On SIGTERM the API turns unready, keeps serving for
  `BASALGO_DRAIN_DELAY`, then finishes open requests. The worker finishes its jobs, or cancels
  them after `BASALGO_SHUTDOWN_TIMEOUT` and River retries them.
- **Logs are JSON with credentials removed.** Probes and Prometheus metrics have their own
  port: `/healthz`, `/readyz`, `/metrics`. Keep it private.

## Load

Measured on 2026-12-31 with `make load` on a 4-core machine that also ran the load generator.
The API had half a CPU and 128 MiB, Postgres one CPU and 512 MiB, Redis a quarter of a CPU and
64 MiB. The tables held 100,000 people and companies. 1,000 of them sent requests, each with a
session, a role check, a rate limit and row-level security. One in ten was a write with a job.

| Requests per second | Served | p50 | p99 | API memory |
|---|---|---|---|---|
| 1,000 | 100% | 1 ms | 126 ms | 17 MiB |
| 2,000 | 93% to 99.7% in three runs | 16 to 74 ms | 149 to 238 ms | 26 to 32 MiB |
| 4,000 | 46%, the rest refused with 503 | 50 ms | 197 ms | 35 MiB |

About 2,000 a second is the ceiling of this hardware, where Postgres too is close to its limit: 100,000 people could each make a request
every 50 seconds. The API runs out of CPU first. With one CPU it served 2,500 a second, and
then Postgres was the limit. Before sign-in and isolation existed, the same half CPU served
3,000: each request now makes two more trips to Postgres to open and close its transaction, one
to check the session and one to Redis.

This does not prove that a finished product will do the same. The demo reads one row by primary
key, there was no TLS and no slow client, and 100,000 open connections were not tried. Run it
again with every feature.

## Configuration

| Variable | Default | |
|---|---|---|
| `BASALGO_DB_URL` | required | as `basalgo_app` |
| `BASALGO_DB_MIGRATE_URL` | required by `migrate` | as `basalgo_migrate` |
| `BASALGO_DB_BOOTSTRAP_URL` | empty | superuser; lets `migrate` create the two roles |
| `BASALGO_REDIS_URL` | required by `api` | `redis://` or `rediss://` |
| `BASALGO_PUBLIC_URL` | required by `api` | `https://` and the name people open, not an IP address; plain HTTP only on localhost |
| `BASALGO_OPERATORS` | empty | addresses of those who run the product, separated by commas; read by `api` |
| `BASALGO_PROXY_HOPS` | `0` | proxies in front of the API that append to `X-Forwarded-For`. If wrong, rate limits by address are wrong |
| `BASALGO_SMTP_URL` | required by `worker` | `smtps://user:pass@host` or `smtp://user:pass@host:587`, both with TLS |
| `BASALGO_MAIL_FROM` | required by `worker` | `Name <address>` |
| `BASALGO_DB_MAX_CONNS` | `10` | per process: replicas × this must fit Postgres |
| `BASALGO_HTTP_ADDR` | `:8080` | public API |
| `BASALGO_ADMIN_ADDR` | `:9090` | probes and metrics |
| `BASALGO_MAX_IN_FLIGHT` | `96` | requests worked on at once |
| `BASALGO_WORKER_CONCURRENCY` | `100` | jobs at once; also caps jobs per 100 ms |
| `BASALGO_DRAIN_DELAY` | `5s` | API only |
| `BASALGO_SHUTDOWN_TIMEOUT` | `15s` | with the drain, keep it under the pod's grace period |
| `BASALGO_WEBHOOKS_ALLOW_PRIVATE` | `false` | lets webhooks reach private addresses and plain HTTP, to try them on one machine. Never in production |
| `BASALGO_DEMO_ENABLED` | `false` | the example module; set it on all three processes |

### Sign-in with other providers

`BASALGO_OIDC` lists their names, such as `google,microsoft`. Only the API reads them. Each needs
an application registered at the provider, with the callback
`<BASALGO_PUBLIC_URL>/login/with/<name>/callback`, and these variables:

| For `google` | |
|---|---|
| `BASALGO_OIDC_GOOGLE_ISSUER` | Google: `https://accounts.google.com`. Microsoft, for every company: `https://login.microsoftonline.com/common/v2.0`. Keycloak: `https://<host>/realms/<realm>` |
| `BASALGO_OIDC_GOOGLE_CLIENT_ID` | |
| `BASALGO_OIDC_GOOGLE_CLIENT_SECRET` | |
| `BASALGO_OIDC_GOOGLE_LABEL` | what the button says after "Continue with"; by default the name |

With `make up`, put them in `.env`, which git ignores. The provider must have the same address
for the browser and for the container. Checked by hand against Keycloak 26.8.4. Google and
Microsoft were not tried with real accounts.

### Payments

Without `BASALGO_STRIPE_SECRET_KEY` nothing is sold and nothing is limited. The API and the
worker both read these:

| Variable | |
|---|---|
| `BASALGO_STRIPE_SECRET_KEY` | a restricted key is enough: write on Customers, Checkout Sessions and Customer portal, read on Products, Prices and Subscriptions |
| `BASALGO_STRIPE_WEBHOOK_SECRET` | of an endpoint at `<BASALGO_PUBLIC_URL>/webhooks/stripe`, for the `customer.subscription.*` events, in snapshot format |
| `BASALGO_STRIPE_PRODUCTS` | the product of each paid plan, such as `pro=prod_123`. Its default price is what people pay |
| `BASALGO_STRIPE_SELLER` | `stripe`: Stripe sells in its own name and pays the VAT ([Managed Payments](https://docs.stripe.com/payments/managed-payments), for 3.5% more). `self`: you sell, you owe the VAT and the invoices, and Stripe Tax must be on |

In Stripe's dashboard, allow customers to switch plans in the customer portal, and choose what
happens when all attempts at a payment fail: cancel the subscription. Until then the company
keeps its plan. Requests are checked against Stripe's own
[stripe-mock](https://github.com/stripe/stripe-mock). No real account has been used yet.

### Roles and memory

Without the bootstrap URL, create both roles first and grant `basalgo_migrate` CREATE on the
database. The worker needs a direct connection or a session pooler, because it uses `LISTEN`.
Set `GOMEMLIMIT` a little under the container's memory limit.

## Develop

```sh
make check         # lint, file size, pinned actions
make test          # unit tests
make integration   # needs BASALGO_TEST_POSTGRES_URL (a superuser on a disposable server) and BASALGO_TEST_REDIS_URL
make smoke         # the real image: signs in, stops the worker, checks that no job is lost
make k3s           # the manifests on a real K3S: releases, restores and alerts
make rules         # the alerts, against invented metrics
make load          # RATE=3000 DURATION=15s make load
```

Several parts come from [Aura](https://github.com/chetto1983/Aura). The limits on admission
follow [Macchina Zero](https://github.com/antirez/macchinazero).

[MIT](LICENSE)
