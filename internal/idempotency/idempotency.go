// Package idempotency lets a program repeat a write when it does not know whether the first
// attempt arrived. With the same Idempotency-Key the work is done once, and every attempt
// gets the first answer.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"io/fs"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
)

//go:embed migrations
var files embed.FS

// Module brings the table, and the job that empties it.
func Module() module.Module {
	migrations, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return module.Module{
		Name: "idempotency", Migrations: migrations,
		Jobs: func(workers *river.Workers, pool *pgxpool.Pool) { river.AddWorker(workers, &cleaner{pool: pool}) },
		Periodic: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return cleanArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true})},
	}
}

// Answer is a successful response.
type Answer struct {
	Status   int
	Location string
	// Body is encoded as JSON.
	Body any
}

// Write runs fn in a transaction of the caller's company and answers with what it returns.
// The answer is stored in the same transaction, so a crash leaves both or neither. input is
// what the request asked, already decoded. An error answers as httpapi.Fail does, and the next attempt starts afresh.
func Write(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, input any, fn func(pgx.Tx) (Answer, error)) {
	ctx, key := r.Context(), r.Header.Get("Idempotency-Key")
	if len(key) > 255 || strings.ContainsFunc(key, func(c rune) bool { return c < ' ' || c > '~' }) {
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_idempotency_key", "Idempotency-Key must have at most 255 characters, all of them printable ASCII.")
		return
	}
	var answer Answer
	var body []byte
	reused := false
	err := auth.InTx(ctx, pool, func(tx pgx.Tx) error {
		tenantID := auth.From(ctx).Tenant.ID
		if key != "" {
			asked, err := json.Marshal([]any{r.Method, r.URL.Path, input})
			if err != nil {
				return err
			}
			sum := sha256.Sum256(asked)
			request := sum[:]
			// A second attempt that arrives while the first still runs waits here for it.
			tag, err := tx.Exec(ctx, `INSERT INTO idempotency.answers (tenant_id, key, request) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, tenantID, key, request)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				var first []byte
				var text string
				if err := tx.QueryRow(ctx, `SELECT request, status, location, body FROM idempotency.answers WHERE tenant_id = $1 AND key = $2`, tenantID, key).
					Scan(&first, &answer.Status, &answer.Location, &text); err != nil {
					return err
				}
				body, reused = []byte(text), !bytes.Equal(first, request)
				return nil
			}
		}
		var err error
		if answer, err = fn(tx); err != nil {
			return err
		}
		if body, err = json.Marshal(answer.Body); err != nil || key == "" {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE idempotency.answers SET status = $3, location = $4, body = $5 WHERE tenant_id = $1 AND key = $2`,
			tenantID, key, answer.Status, answer.Location, string(body))
		return err
	})
	switch {
	case err != nil:
		httpapi.Fail(w, r, err)
	case reused:
		httpapi.WriteError(w, r, http.StatusUnprocessableEntity, "idempotency_key_reused", "This Idempotency-Key was used for a different request.")
	default:
		if answer.Location != "" {
			w.Header().Set("Location", answer.Location)
		}
		httpapi.WriteJSON(w, answer.Status, json.RawMessage(body))
	}
}

type cleanArgs struct{}

func (cleanArgs) Kind() string { return "idempotency.delete_old" }

type cleaner struct {
	river.WorkerDefaults[cleanArgs]
	pool *pgxpool.Pool
}

func (c *cleaner) Work(ctx context.Context, _ *river.Job[cleanArgs]) error {
	_, err := c.pool.Exec(ctx, `SELECT idempotency.delete_old()`)
	return err
}
