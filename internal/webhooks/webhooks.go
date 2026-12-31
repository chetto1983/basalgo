// Package webhooks tells customers' programs what happened in their company. Messages follow
// https://www.standardwebhooks.com, so receivers can check them with an existing library.
package webhooks

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/web"
)

//go:embed migrations pages
var files embed.FS

func sub(dir string) fs.FS {
	d, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return d
}

// Module returns the feature. allowPrivate lets messages go to private addresses and over
// plain HTTP, for tests on one machine.
func Module(allowPrivate bool) module.Module {
	return module.Module{
		Name: "webhooks", Migrations: sub("migrations"),
		Routes: func(d module.Deps) []httpapi.Route {
			h := handler{Deps: d, allowPrivate: allowPrivate, page: web.Page(sub("pages"), "webhooks.html")}
			return []httpapi.Route{
				{Pattern: "GET /c/{company}/webhooks", Access: httpapi.Admin, Handler: h.show},
				{Pattern: "POST /c/{company}/webhooks", Access: httpapi.Admin, Handler: h.create},
				{Pattern: "POST /c/{company}/webhooks/{id}/test", Access: httpapi.Admin, Handler: h.test},
				{Pattern: "POST /c/{company}/webhooks/{id}/enable", Access: httpapi.Admin, Handler: h.enable},
				{Pattern: "POST /c/{company}/webhooks/{id}/delete", Access: httpapi.Admin, Handler: h.remove},
				{Pattern: "POST /c/{company}/webhooks/deliveries/{id}/repeat", Access: httpapi.Admin, Handler: h.repeat},
			}
		},
		Jobs: func(workers *river.Workers, pool *pgxpool.Pool) {
			river.AddWorker(workers, &deliverer{pool: pool, http: newClient(allowPrivate)})
			river.AddWorker(workers, &cleaner{pool: pool})
		},
		Periodic: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(6*time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return cleanArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true})},
	}
}

// Publish sends an event to every address of the company that tx acts for. It becomes real
// when tx commits. data is part of the public API: describe it in the module's openapi.json.
func Publish(ctx context.Context, tx pgx.Tx, queue *jobs.Client, kind string, data any) error {
	return publish(ctx, tx, queue, kind, data, "")
}

// publish sends to one address when endpointID is not empty.
func publish(ctx context.Context, tx pgx.Tx, queue *jobs.Client, kind string, data any, endpointID string) error {
	body, err := json.Marshal(struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Data      any       `json:"data"`
	}{kind, time.Now().UTC(), data})
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `
		INSERT INTO webhooks.deliveries (tenant_id, endpoint_id, type, body)
		SELECT tenant_id, id, $1, $2 FROM webhooks.endpoints
		WHERE tenant_id = current_setting('basalgo.tenant_id')::uuid AND disabled_at IS NULL AND ($3 = '' OR id::text = $3)
		RETURNING id::text, tenant_id::text`, kind, string(body), endpointID)
	if err != nil {
		return err
	}
	work, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p river.InsertManyParams, err error) {
		var args deliverArgs
		err = row.Scan(&args.DeliveryID, &args.TenantID)
		p.Args = args
		return p, err
	})
	if err != nil || len(work) == 0 {
		return err
	}
	_, err = queue.InsertManyTx(ctx, tx, work)
	return err
}

type cleanArgs struct{}

func (cleanArgs) Kind() string { return "webhooks.delete_old" }

type cleaner struct {
	river.WorkerDefaults[cleanArgs]
	pool *pgxpool.Pool
}

func (c *cleaner) Work(ctx context.Context, _ *river.Job[cleanArgs]) error {
	_, err := c.pool.Exec(ctx, `SELECT webhooks.delete_old()`)
	return err
}
