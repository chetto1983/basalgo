package accounts

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/web"
)

const supportLife = time.Hour

type customer struct {
	ID, Slug, Name string
	CreatedAt      time.Time
	DeleteAfter    *time.Time
	Members        int64
	SupportUntil   *time.Time
}

type operatorView struct {
	Search, Problem string
	Companies       []customer
}

func (h handler) showOperator(w http.ResponseWriter, r *http.Request) {
	h.renderOperator(w, r, http.StatusOK, r.URL.Query().Get("search"), "")
}

func (h handler) renderOperator(w http.ResponseWriter, r *http.Request, status int, search, problem string) {
	v := operatorView{Search: strings.TrimSpace(search), Problem: problem}
	rows, err := h.Pool.Query(r.Context(), `
		SELECT id::text, slug, name, created_at, delete_after, members, support_until FROM accounts.find_companies($1, $2)`,
		v.Search, auth.From(r.Context()).UserID)
	if err == nil {
		v.Companies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[customer])
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.operator, v)
}

// openSupport lets the operator look into a company for an hour, without changing anything.
// The company reads who looked and why in its activity.
func (h handler) openSupport(w http.ResponseWriter, r *http.Request) {
	reason, ok := parseLine(r.PostFormValue("reason"), 200)
	if !ok {
		h.renderOperator(w, r, http.StatusUnprocessableEntity, "", "Say why, in 1 to 200 characters. The company will read it.")
		return
	}
	var slug string
	h.support(w, r, func(ctx context.Context, tx pgx.Tx, tenantID, userID string) error {
		if err := tx.QueryRow(ctx, `SELECT slug FROM accounts.tenants WHERE id = $1`, tenantID).Scan(&slug); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO accounts.support (tenant_id, user_id, reason, expires_at) VALUES ($1, $2, $3, now() + $4)
			ON CONFLICT (tenant_id, user_id) DO UPDATE SET reason = excluded.reason, expires_at = excluded.expires_at`,
			tenantID, userID, reason, supportLife); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "support.open", "from "+web.Product+" support opened read-only access for 1 hour: "+reason)
	}, func() string { return "/c/" + slug })
}

func (h handler) closeSupport(w http.ResponseWriter, r *http.Request) {
	h.support(w, r, func(ctx context.Context, tx pgx.Tx, tenantID, userID string) error {
		tag, err := tx.Exec(ctx, `DELETE FROM accounts.support WHERE tenant_id = $1 AND user_id = $2 AND expires_at > now()`, tenantID, userID)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return audit.Record(ctx, tx, "support.close", "closed the support access")
	}, func() string { return "/operator" })
}

func (h handler) support(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, tx pgx.Tx, tenantID, userID string) error, next func() string) {
	tenantID, me := r.PathValue("id"), auth.From(r.Context())
	if !auth.IsUUID(tenantID) {
		notFound(w, r)
		return
	}
	err := auth.Scope{UserID: me.UserID, TenantID: tenantID}.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		return fn(r.Context(), tx, tenantID, me.UserID)
	})
	switch {
	case db.IsNoRows(err):
		notFound(w, r)
	case err != nil:
		httpapi.Fail(w, r, err)
	default:
		seeOther(w, r, next())
	}
}
