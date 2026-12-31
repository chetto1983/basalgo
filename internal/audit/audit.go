// Package audit records who did what in a company. A record is written in the transaction of
// the change it describes, so neither exists without the other, and Postgres lets the
// application add records but not touch them.
package audit

import (
	"context"
	"embed"
	"io/fs"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
)

//go:embed migrations
var files embed.FS

// Schema is where the records live.
func Schema() db.Schema {
	migrations, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return db.Schema{Name: "audit", Migrations: migrations}
}

// Record adds an event to the company that tx acts for. Action is for programs, such as
// "member.remove". Summary is for people, and follows the actor: "removed bruno@example.com".
func Record(ctx context.Context, tx pgx.Tx, action, summary string) error {
	actor, actorID := "The system", ""
	if p := auth.From(ctx); p != nil {
		actor, actorID = p.Email, p.UserID
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO audit.events (tenant_id, actor_id, actor, action, summary)
		VALUES (current_setting('basalgo.tenant_id')::uuid, nullif($1, '')::uuid, $2, $3, $4)`,
		actorID, actor, action, summary)
	return err
}

// Event is a record as people read it.
type Event struct {
	ID             int64
	At             time.Time
	Actor, Summary string
}

// PageSize is how many events List returns at most.
const PageSize = 100

// List returns the events of the company that tx acts for, the latest first, older than before.
func List(ctx context.Context, tx pgx.Tx, before int64) ([]Event, error) {
	rows, err := tx.Query(ctx, `SELECT id, at, actor, summary FROM audit.events WHERE id < $1 ORDER BY id DESC LIMIT $2`, before, PageSize)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Event])
}
