# Basalgo

A SaaS boilerplate in Go, built to serve many users from very little hardware. One 27 MB
image runs three commands: `api`, `worker` and `migrate`. Postgres is the only dependency.

**Status: skeleton.** There is no sign-in, tenant, payment, Redis or Kubernetes manifest yet.
Do not expose it.

## Try it

You need Docker.

```sh
make up
curl localhost:8080/v1/pings -d '{"message":"hello"}'   # 202, with an id
curl localhost:8080/v1/pings/<id>                       # processed_at is set by the worker
make down
```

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
- **It scales by process.** API and worker replicas carry all enabled modules.

## How it works

- **API and worker are separate processes.** The API writes a row and its job in one
  transaction, so neither exists without the other. The worker runs the job. Each can stop,
  restart or scale alone. The queue is [River](https://riverqueue.com), on Postgres.
- **Jobs run at least once.** Write them so that a second run does no harm.
- **Overload is refused, not queued.** Each API process works on 96 requests at once. Others
  wait up to 250 ms and then get a 503 with `Retry-After`. Bodies stop at 64 KiB and requests
  at 5 seconds.
- **The app role owns nothing.** `basalgo_migrate` owns the tables, `basalgo_app` gets only
  what each migration grants. A process started with a role that bypasses row-level security
  refuses to run, so tenant isolation can rely on Postgres.
- **Migrations run first, on their own.** The API and the worker refuse an older schema and
  accept a newer one, so each migration must leave the previous release working.
- **Shutdown loses nothing accepted.** On SIGTERM the API turns unready, keeps serving for
  `BASALGO_DRAIN_DELAY`, then finishes open requests. The worker finishes its jobs, or cancels
  them after `BASALGO_SHUTDOWN_TIMEOUT` and River retries them.
- **Logs are JSON with credentials removed.** Probes and Prometheus metrics have their own
  port: `/healthz`, `/readyz`, `/metrics`. Keep it private.

## Load

Measured on 2026-12-31 with `make load` on a 4-core machine that also ran the load generator.
The API had half a CPU and 128 MiB, Postgres one CPU and 512 MiB. One request in ten was a
write with a job.

| Requests per second | Served | p50 | p99 | API memory |
|---|---|---|---|---|
| 1,000 | 100% | 0.5 ms | 2 ms | 8 MiB |
| 3,000 | 100% | 0.5 ms | 29 ms | 15 MiB |
| 8,000 | 44%, the rest refused with 503 | 39 ms | 139 ms | 41 MiB |

At 3,000 a second, 100,000 people could each make a request every 33 seconds. This does not
prove that a finished product will: the demo query is one row by primary key on a small table,
with no sign-in, TLS or slow clients, and 100,000 open connections were not tried. Run it
again with every feature.

## Configuration

| Variable | Default | |
|---|---|---|
| `BASALGO_DB_URL` | required | as `basalgo_app` |
| `BASALGO_DB_MIGRATE_URL` | required by `migrate` | as `basalgo_migrate` |
| `BASALGO_DB_BOOTSTRAP_URL` | empty | superuser; lets `migrate` create the two roles |
| `BASALGO_DB_MAX_CONNS` | `10` | per process: replicas × this must fit Postgres |
| `BASALGO_HTTP_ADDR` | `:8080` | public API |
| `BASALGO_ADMIN_ADDR` | `:9090` | probes and metrics |
| `BASALGO_MAX_IN_FLIGHT` | `96` | requests worked on at once |
| `BASALGO_WORKER_CONCURRENCY` | `100` | jobs at once; also caps jobs per 100 ms |
| `BASALGO_DRAIN_DELAY` | `5s` | API only |
| `BASALGO_SHUTDOWN_TIMEOUT` | `15s` | with the drain, keep it under the pod's grace period |
| `BASALGO_DEMO_ENABLED` | `false` | the unauthenticated example module; set it on all three processes |

Without the bootstrap URL, create both roles first and grant `basalgo_migrate` CREATE on the
database. The worker needs a direct connection or a session pooler, because it uses `LISTEN`.
Set `GOMEMLIMIT` a little under the container's memory limit.

## Develop

```sh
make check         # lint, file size, pinned actions
make test          # unit tests
make integration   # needs BASALGO_TEST_POSTGRES_URL, a superuser on a disposable server
make smoke         # the real image: stops the worker, then checks that no job is lost
make load          # RATE=3000 DURATION=15s make load
```

Several parts come from [Aura](https://github.com/chetto1983/Aura). The limits on admission
follow [Macchina Zero](https://github.com/antirez/macchinazero).

[MIT](LICENSE)
