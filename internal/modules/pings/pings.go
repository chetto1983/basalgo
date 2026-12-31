// Package pings is the example module: the API stores a row and its job in one transaction,
// the worker marks the row processed. Copy its shape for a real feature, then delete it. Its
// routes have no authentication, so it is enabled only by BASALGO_DEMO_ENABLED.
package pings

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
)

//go:embed migrations
var files embed.FS

// Module returns the feature.
func Module() module.Module {
	migrations, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return module.Module{Name: "pings", Migrations: migrations, Routes: routes, Jobs: addJobs}
}

const maxMessage = 200 // characters, as the table's CHECK

type ping struct {
	ID          string     `json:"id"`
	Message     string     `json:"message"`
	CreatedAt   time.Time  `json:"created_at"`
	ProcessedAt *time.Time `json:"processed_at"`
}

type processArgs struct {
	PingID string `json:"ping_id"`
}

func (processArgs) Kind() string { return "ping.process" }

func routes(pool *pgxpool.Pool, queue *jobs.Client) []httpapi.Route {
	h := handler{pool, queue}
	return []httpapi.Route{
		{Pattern: "POST /v1/pings", Handler: h.create},
		{Pattern: "GET /v1/pings/{id}", Handler: h.get},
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
		httpapi.WriteError(w, http.StatusBadRequest, "invalid_json", `Send {"message": "..."}.`)
		return
	}
	// Postgres text cannot store NUL.
	if n := utf8.RuneCountInString(in.Message); n < 1 || n > maxMessage || strings.ContainsRune(in.Message, 0) {
		httpapi.WriteError(w, http.StatusUnprocessableEntity, "invalid_message", "message must have 1 to 200 characters.")
		return
	}
	p := ping{Message: in.Message}
	err := pgx.BeginFunc(r.Context(), h.pool, func(tx pgx.Tx) error {
		row := tx.QueryRow(r.Context(),
			`INSERT INTO pings.pings (message) VALUES ($1) RETURNING id::text, created_at`, p.Message)
		if err := row.Scan(&p.ID, &p.CreatedAt); err != nil {
			return err
		}
		_, err := h.queue.InsertTx(r.Context(), tx, processArgs{PingID: p.ID}, nil)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	w.Header().Set("Location", "/v1/pings/"+p.ID)
	httpapi.WriteJSON(w, http.StatusAccepted, p)
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func (h handler) get(w http.ResponseWriter, r *http.Request) {
	p := ping{ID: r.PathValue("id")}
	err := pgx.ErrNoRows
	if uuidPattern.MatchString(p.ID) {
		err = h.pool.QueryRow(r.Context(),
			`SELECT message, created_at, processed_at FROM pings.pings WHERE id = $1`, p.ID).
			Scan(&p.Message, &p.CreatedAt, &p.ProcessedAt)
	}
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		httpapi.WriteError(w, http.StatusNotFound, "not_found", "No such ping.")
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
	_, err := p.pool.Exec(ctx,
		`UPDATE pings.pings SET processed_at = now() WHERE id = $1 AND processed_at IS NULL`, job.Args.PingID)
	return err
}
