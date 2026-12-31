package accounts

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/web"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

var companiesPerUser = limit.Rule{Name: "companies", Max: 10, Window: 24 * time.Hour}

type membership struct{ Slug, Name, Role string }

type pending struct{ ID, Company, Role string }

type homeView struct {
	Companies   []membership
	Invitations []pending
	Problem     string
}

func (h handler) showHome(w http.ResponseWriter, r *http.Request) {
	h.renderHome(w, r, http.StatusOK, "")
}

func (h handler) renderHome(w http.ResponseWriter, r *http.Request, status int, problem string) {
	v := homeView{Problem: problem}
	me := auth.From(r.Context())
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(r.Context(), `
			SELECT t.slug, t.name, m.role FROM accounts.members m JOIN accounts.tenants t ON t.id = m.tenant_id
			WHERE m.user_id = $1 ORDER BY t.name, t.slug`, me.UserID)
		if err != nil {
			return err
		}
		if v.Companies, err = pgx.CollectRows(rows, pgx.RowToStructByPos[membership]); err != nil {
			return err
		}
		rows, err = tx.Query(r.Context(), `
			SELECT i.id::text, t.name, i.role FROM accounts.invitations i JOIN accounts.tenants t ON t.id = i.tenant_id
			WHERE i.email = $1 AND i.expires_at > now() ORDER BY t.name`, me.Email)
		if err != nil {
			return err
		}
		v.Invitations, err = pgx.CollectRows(rows, pgx.RowToStructByPos[pending])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.home, v)
}

func (h handler) createCompany(w http.ResponseWriter, r *http.Request) {
	name, ok := parseName(r.PostFormValue("name"))
	if !ok {
		h.renderHome(w, r, http.StatusUnprocessableEntity, "Use 1 to 100 characters for the name.")
		return
	}
	userID := auth.From(r.Context()).UserID
	if ok, err := h.Limits.Allow(r.Context(), companiesPerUser, userID); err == nil && !ok {
		httpapi.TooMany(w, r, companiesPerUser)
		return
	}
	slug, err := h.insertCompany(r.Context(), userID, name, slugify(name))
	if db.IsUniqueViolation(err) {
		// The address is taken: add a few random characters.
		slug, err = h.insertCompany(r.Context(), userID, name, slugify(name)+"-"+strings.ToLower(rand.Text()[:6]))
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	seeOther(w, r, "/c/"+slug)
}

func (h handler) insertCompany(ctx context.Context, userID, name, slug string) (string, error) {
	var id string
	if err := h.Pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&id); err != nil {
		return "", err
	}
	return slug, auth.Scope{UserID: userID, TenantID: id}.InTx(ctx, h.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO accounts.tenants (id, slug, name) VALUES ($1, $2, $3)`, id, slug, name); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO accounts.members (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`, id, userID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "company.create", "created "+name)
	})
}

// slugify makes the readable part of a company's address.
func slugify(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteRune(c)
		case strings.ContainsRune("àáâãä", c):
			b.WriteByte('a')
		case strings.ContainsRune("èéêë", c):
			b.WriteByte('e')
		case strings.ContainsRune("ìíîï", c):
			b.WriteByte('i')
		case strings.ContainsRune("òóôõö", c):
			b.WriteByte('o')
		case strings.ContainsRune("ùúûü", c):
			b.WriteByte('u')
		case c == '\'' || c == '.' || c == '’':
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
		if b.Len() >= 40 {
			break
		}
	}
	if slug := strings.Trim(b.String(), "-"); slug != "" {
		return slug
	}
	return "company"
}

// invitationTenant finds an invitation addressed to the caller. Without a tenant in scope,
// row-level security shows only those.
func (h handler) invitationTenant(r *http.Request) (tenantID string, err error) {
	id := r.PathValue("id")
	if !auth.IsUUID(id) {
		return "", pgx.ErrNoRows
	}
	err = auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `
			SELECT tenant_id::text FROM accounts.invitations WHERE id = $1 AND email = $2 AND expires_at > now()`,
			id, auth.From(r.Context()).Email).Scan(&tenantID)
	})
	return tenantID, err
}

func (h handler) acceptInvitation(w http.ResponseWriter, r *http.Request) { h.answer(w, r, true) }

func (h handler) declineInvitation(w http.ResponseWriter, r *http.Request) { h.answer(w, r, false) }

func (h handler) answer(w http.ResponseWriter, r *http.Request, accept bool) {
	me := auth.From(r.Context())
	tenantID, err := h.invitationTenant(r)
	var slug string
	if err == nil {
		err = auth.Scope{UserID: me.UserID, TenantID: tenantID}.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
			var role string
			// The invitation may have been cancelled or changed since it was found.
			if err := tx.QueryRow(r.Context(), `
				DELETE FROM accounts.invitations WHERE id = $1 AND email = $2 AND expires_at > now() RETURNING role`,
				r.PathValue("id"), me.Email).Scan(&role); err != nil {
				return err
			}
			if !accept {
				return audit.Record(r.Context(), tx, "invitation.decline", "declined the invitation")
			}
			if err := audit.Record(r.Context(), tx, "invitation.accept", "joined as "+role); err != nil {
				return err
			}
			if _, err := tx.Exec(r.Context(), `
				INSERT INTO accounts.members (tenant_id, user_id, role) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
				tenantID, me.UserID, role); err != nil {
				return err
			}
			if err := webhooks.Publish(r.Context(), tx, h.Queue, "member.join", memberEvent{me.UserID, me.Email}); err != nil {
				return err
			}
			return tx.QueryRow(r.Context(), `SELECT slug FROM accounts.tenants WHERE id = $1`, tenantID).Scan(&slug)
		})
	}
	switch {
	case db.IsNoRows(err):
		notFound(w, r)
	case err != nil:
		httpapi.Fail(w, r, err)
	case accept:
		seeOther(w, r, "/c/"+slug)
	default:
		seeOther(w, r, "/")
	}
}
