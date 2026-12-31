package accounts

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/web"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

// graceDays is how long a company can still be saved.
const graceDays = 14

const day = "2 January 2006"

func (h handler) scheduleDeletion(w http.ResponseWriter, r *http.Request) {
	me := auth.From(r.Context())
	if strings.TrimSpace(r.PostFormValue("name")) != me.Tenant.Name {
		h.renderCompany(w, r, http.StatusUnprocessableEntity, "To delete the company, type its name exactly as it is.")
		return
	}
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		var at time.Time
		err := tx.QueryRow(ctx, `
			UPDATE accounts.tenants SET delete_after = now() + make_interval(days => $2)
			WHERE id = $1 AND delete_after IS NULL RETURNING delete_after`, tenant.ID, graceDays).Scan(&at)
		if db.IsNoRows(err) {
			return nil // asked twice
		}
		if err != nil {
			return err
		}
		date := at.UTC().Format(day)
		if err := audit.Record(ctx, tx, "company.delete", "asked to delete the company on "+date); err != nil {
			return err
		}
		return mailOwners(ctx, tx, h.Queue, tenant.ID, fmt.Sprintf("%s will be deleted on %s", tenant.Name, date),
			fmt.Sprintf("%s asked to delete %s and all its data. It works as usual until %s, and any owner can keep it:\n%s/c/%s\n",
				me.Email, tenant.Name, date, h.PublicURL, tenant.Slug))
	})
}

func (h handler) cancelDeletion(w http.ResponseWriter, r *http.Request) {
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		// Once its time has come it is too late: the work may have begun outside the database.
		tag, err := tx.Exec(ctx, `UPDATE accounts.tenants SET delete_after = NULL WHERE id = $1 AND delete_after > now()`, tenant.ID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Record(ctx, tx, "company.keep", "decided to keep the company")
	})
}

func mailOwners(ctx context.Context, tx pgx.Tx, queue *jobs.Client, tenantID, subject, text string) error {
	rows, err := tx.Query(ctx, `
		SELECT u.email FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id
		WHERE m.tenant_id = $1 AND m.role = 'owner'`, tenantID)
	if err != nil {
		return err
	}
	owners, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(owners) == 0 {
		return err
	}
	letters := make([]river.InsertManyParams, len(owners))
	for i, owner := range owners {
		letters[i].Args = mail.Job{To: owner, Subject: subject, Text: text, ExpiresAt: time.Now().Add(graceDays * 24 * time.Hour)}
	}
	_, err = queue.InsertManyTx(ctx, tx, letters)
	return err
}

type findDueArgs struct{}

func (findDueArgs) Kind() string { return "accounts.find_due" }

// dueFinder gives each company to delete its own job, so that one failure does not stop the others.
type dueFinder struct {
	river.WorkerDefaults[findDueArgs]
	pool *pgxpool.Pool
}

func (f *dueFinder) Work(ctx context.Context, _ *river.Job[findDueArgs]) error {
	rows, err := f.pool.Query(ctx, `SELECT accounts.due_for_erasure()::text`)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(due) == 0 {
		return err
	}
	work := make([]river.InsertManyParams, len(due))
	for i, id := range due {
		work[i] = river.InsertManyParams{Args: eraseArgs{id}, InsertOpts: &river.InsertOpts{UniqueOpts: river.UniqueOpts{ByArgs: true}}}
	}
	_, err = river.ClientFromContext[pgx.Tx](ctx).InsertMany(ctx, work)
	return err
}

type eraseArgs struct {
	TenantID string `json:"tenant_id"`
}

func (eraseArgs) Kind() string { return "accounts.erase" }

type eraser struct {
	river.WorkerDefaults[eraseArgs]
	pool    *pgxpool.Pool
	outside []Forget
}

// Timeout allows for a company with millions of rows.
func (*eraser) Timeout(*river.Job[eraseArgs]) time.Duration { return 10 * time.Minute }

func (e *eraser) Work(ctx context.Context, job *river.Job[eraseArgs]) error {
	scope := auth.Scope{TenantID: job.Args.TenantID}
	var name string
	err := scope.InTx(ctx, e.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT name FROM accounts.tenants WHERE id = $1 AND delete_after <= now()`, job.Args.TenantID).Scan(&name)
	})
	if db.IsNoRows(err) {
		return nil // an earlier attempt did it
	}
	if err != nil {
		return err
	}
	// First what is elsewhere: our rows say where to find it.
	for _, forget := range e.outside {
		if err := forget(ctx, e.pool, job.Args.TenantID); err != nil {
			return err
		}
	}
	return scope.InTx(ctx, e.pool, func(tx pgx.Tx) error {
		if err := mailOwners(ctx, tx, river.ClientFromContext[pgx.Tx](ctx), job.Args.TenantID, name+" was deleted",
			fmt.Sprintf("%s and all its data were deleted from %s, as an owner asked. Backups keep a copy until they expire.\n", name, web.Product)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT accounts.erase($1)`, job.Args.TenantID)
		return err
	})
}

// deleteAccount deletes the person at once. Their companies stay, with the record of what
// they did there.
func (h handler) deleteAccount(w http.ResponseWriter, r *http.Request) {
	ctx, me := r.Context(), auth.From(r.Context())
	refuse := func(why string) {
		h.renderAccount(w, r, http.StatusUnprocessableEntity, accountView{Name: me.Name, Problem: why})
	}
	if email, _ := parseEmail(r.PostFormValue("email")); email != me.Email {
		refuse("To delete your account, type your email address.")
		return
	}
	err := auth.InTx(ctx, h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT tenant_id::text FROM accounts.members WHERE user_id = $1 ORDER BY tenant_id`, me.UserID)
		if err != nil {
			return err
		}
		companies, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		for _, id := range companies {
			if err := h.leaveForGood(ctx, tx, id, me); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `DELETE FROM accounts.users WHERE id = $1`, me.UserID); err != nil {
			return err
		}
		_, err = h.Queue.InsertTx(ctx, tx, mail.Job{
			To: me.Email, Subject: "Your " + web.Product + " account was deleted",
			Text:      "Your account, passkeys and sessions were deleted. Companies you were in keep the record of what you did there.\n",
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}, nil)
		return err
	})
	if p, ok := asProblem(err); ok {
		refuse(p)
		return
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.cookies.clear(w, "session")
	seeOther(w, r, "/login")
}

// leaveForGood brings the company into the transaction's scope and records the departure. A
// company needs an owner, unless it is about to be deleted.
func (h handler) leaveForGood(ctx context.Context, tx pgx.Tx, tenantID string, me *auth.Principal) error {
	if _, err := tx.Exec(ctx, `SELECT set_config('basalgo.tenant_id', $1, true)`, tenantID); err != nil {
		return err
	}
	var name string
	var ending bool
	if err := tx.QueryRow(ctx, `SELECT name, delete_after IS NOT NULL FROM accounts.tenants WHERE id = $1 FOR UPDATE`, tenantID).Scan(&name, &ending); err != nil {
		return err
	}
	var owned bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT FROM accounts.members WHERE tenant_id = $1 AND role = 'owner' AND user_id <> $2)`, tenantID, me.UserID).Scan(&owned); err != nil {
		return err
	}
	if !owned && !ending {
		return problem("You are the only owner of " + name + ". Make someone else an owner, or delete the company first.")
	}
	if err := audit.Record(ctx, tx, "member.delete", "deleted their account"); err != nil {
		return err
	}
	return webhooks.Publish(ctx, tx, h.Queue, "member.leave", memberEvent{me.UserID, me.Email})
}
