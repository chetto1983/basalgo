// Package pings is the example module: the API stores a row and its job in one transaction,
// the worker marks the row processed. Every row belongs to a company, and
// row-level security keeps the others out. Copy its shape for a real feature, then delete it.
// BASALGO_DEMO_ENABLED turns it on.
package pings

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/idempotency"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

//go:embed migrations
var files embed.FS

//go:embed openapi.json
var openAPI []byte

// Module returns the feature.
func Module() module.Module {
	migrations, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return module.Module{Name: "pings", Migrations: migrations, OpenAPI: openAPI, Routes: routes, Jobs: addJobs}
}

const maxMessage = 200 // characters, as the table's CHECK

type ping struct {
	ID          string     `json:"id"`
	Message     string     `json:"message"`
	CreatedAt   time.Time  `json:"created_at"`
	ProcessedAt *time.Time `json:"processed_at"`
}

type processArgs struct {
	TenantID string `json:"tenant_id"`
	PingID   string `json:"ping_id"`
}

func (processArgs) Kind() string { return "ping.process" }

func routes(d module.Deps) []httpapi.Route {
	h := handler{d.Pool, d.Queue}
	return []httpapi.Route{
		{Pattern: "POST /v1/companies/{company}/pings", Access: httpapi.Member, Handler: h.create},
		{Pattern: "GET /v1/companies/{company}/pings/{id}", Access: httpapi.Member, Handler: h.get},
	}
}

type handler struct {
	pool  *pgxpool.Pool
	queue *jobs.Client
}

func (h handler) create(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Message string `json:"message"`
	}
	if err := httpapi.DecodeJSON(r, &in); err != nil {
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_json", `Send {"message": "..."}.`)
		return
	}
	// Postgres text cannot store NUL.
	if n := utf8.RuneCountInString(in.Message); n < 1 || n > maxMessage || strings.ContainsRune(in.Message, 0) {
		httpapi.WriteError(w, r, http.StatusUnprocessableEntity, "invalid_message", "message must have 1 to 200 characters.")
		return
	}
	tenant := auth.From(r.Context()).Tenant
	p := ping{Message: in.Message}
	idempotency.Write(w, r, h.pool, in, func(tx pgx.Tx) (a idempotency.Answer, err error) {
		row := tx.QueryRow(r.Context(),
			`INSERT INTO pings.pings (tenant_id, message) VALUES ($1, $2) RETURNING id::text, created_at`, tenant.ID, p.Message)
		if err := row.Scan(&p.ID, &p.CreatedAt); err != nil {
			return a, err
		}
		_, err = h.queue.InsertTx(r.Context(), tx, processArgs{TenantID: tenant.ID, PingID: p.ID}, nil)
		return idempotency.Answer{Status: http.StatusAccepted, Location: "/v1/companies/" + tenant.Slug + "/pings/" + p.ID, Body: p}, err
	})
}

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	p := ping{ID: r.PathValue("id")}
	err := pgx.ErrNoRows
	if auth.IsUUID(p.ID) {
		err = auth.InTx(r.Context(), h.pool, func(tx pgx.Tx) error {
			return tx.QueryRow(r.Context(),
				`SELECT message, created_at, processed_at FROM pings.pings WHERE id = $1`, p.ID).
				Scan(&p.Message, &p.CreatedAt, &p.ProcessedAt)
		})
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpapi.WriteError(w, r, http.StatusNotFound, "not_found", "No such ping.")
	case err != nil:
		httpapi.Fail(w, r, err)
	default:
		httpapi.WriteJSON(w, http.StatusOK, p)
	}
}

func addJobs(workers *river.Workers, pool *pgxpool.Pool) {
	river.AddWorker(workers, &processor{pool: pool})
}

type processor struct {
	river.WorkerDefaults[processArgs]
	pool *pgxpool.Pool
}

// Work can run more than once for the same job, so the first processing time is kept.
func (p *processor) Work(ctx context.Context, job *river.Job[processArgs]) error {
	return auth.Scope{TenantID: job.Args.TenantID}.InTx(ctx, p.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx,
			`UPDATE pings.pings SET processed_at = now() WHERE id = $1 AND processed_at IS NULL`, job.Args.PingID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return webhooks.Publish(ctx, tx, river.ClientFromContext[pgx.Tx](ctx), "ping.processed", map[string]string{"id": job.Args.PingID})
	})
}
