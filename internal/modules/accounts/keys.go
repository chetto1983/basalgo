package accounts

import (
	"context"
	"fmt"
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

const (
	// keyPrefix lets people and secret scanners recognise a key that ended in the wrong place.
	keyPrefix = "basalgo_"
	maxKeys   = 20
)

// AuthenticateKey implements httpapi.Authenticator.
func (s Sessions) AuthenticateKey(ctx context.Context, key, slug string) (*auth.Principal, error) {
	if !strings.HasPrefix(key, keyPrefix) || len(key) != len(keyPrefix)+tokenLength {
		return nil, nil
	}
	var p auth.Principal
	var name string
	var tenantID, tenantSlug, tenantName *string
	var role auth.Role
	err := s.Pool.QueryRow(ctx, `
		SELECT key_id::text, name, tenant_id::text, tenant_slug, tenant_name, role FROM accounts.authenticate_key($1, $2)`, hash(key), slug).
		Scan(&p.KeyID, &name, &tenantID, &tenantSlug, &tenantName, &role)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.Email = "The API key " + name // what the record of activity shows
	if tenantID != nil {
		p.Tenant = &auth.Tenant{ID: *tenantID, Slug: *tenantSlug, Name: *tenantName, Role: role}
	}
	return &p, nil
}

type apiKey struct {
	ID, Name, Role, Start string
	CreatedAt             time.Time
	UsedAt                *time.Time
}

type keysView struct {
	Company *auth.Tenant
	Keys    []apiKey
	// New is shown once, right after its creation.
	New, Problem string
}

func (keysView) MaxKeys() int { return maxKeys }

func (v keysView) CanManage() bool { return v.Company.Role.Includes(auth.Admin) }

func (h handler) showKeys(w http.ResponseWriter, r *http.Request) {
	h.renderKeys(w, r, http.StatusOK, keysView{})
}

func (h handler) renderKeys(w http.ResponseWriter, r *http.Request, status int, v keysView) {
	v.Company = auth.From(r.Context()).Tenant
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(r.Context(), `
			SELECT id::text, name, role, start, created_at, used_at FROM accounts.api_keys WHERE tenant_id = $1 ORDER BY created_at DESC`, v.Company.ID)
		if err != nil {
			return err
		}
		v.Keys, err = pgx.CollectRows(rows, pgx.RowToStructByPos[apiKey])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.keys, v)
}

func (h handler) createKey(w http.ResponseWriter, r *http.Request) {
	name, ok := parseName(r.PostFormValue("name"))
	role := auth.Role(r.PostFormValue("role"))
	if !ok || role != auth.Admin && role != auth.Member {
		h.renderKeys(w, r, http.StatusUnprocessableEntity, keysView{Problem: "Use 1 to 100 characters for the name and choose a role."})
		return
	}
	key := keyPrefix + newToken()
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		tenantID := auth.From(r.Context()).Tenant.ID
		tag, err := tx.Exec(r.Context(), `
			INSERT INTO accounts.api_keys (tenant_id, name, role, start, key_hash)
			SELECT $1, $2, $3, $4, $5 WHERE (SELECT count(*) FROM accounts.api_keys WHERE tenant_id = $1) < $6`,
			tenantID, name, role, key[:len(keyPrefix)+4], hash(key), maxKeys)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return problem(fmt.Sprintf("A company can have %d keys. Delete one that nobody uses.", maxKeys))
		}
		return audit.Record(r.Context(), tx, "key.create", fmt.Sprintf("created the API key %s as %s", name, role))
	})
	if p, ok := asProblem(err); ok {
		h.renderKeys(w, r, http.StatusUnprocessableEntity, keysView{Problem: p})
		return
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.renderKeys(w, r, http.StatusOK, keysView{New: key})
}

func (h handler) deleteKey(w http.ResponseWriter, r *http.Request) {
	id, tenant := r.PathValue("id"), auth.From(r.Context()).Tenant
	err := pgx.ErrNoRows
	if auth.IsUUID(id) {
		err = auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
			var name string
			if err := tx.QueryRow(r.Context(), `DELETE FROM accounts.api_keys WHERE id = $1 AND tenant_id = $2 RETURNING name`, id, tenant.ID).Scan(&name); err != nil {
				return err
			}
			return audit.Record(r.Context(), tx, "key.delete", "deleted the API key "+name)
		})
	}
	switch {
	case db.IsNoRows(err):
		notFound(w, r)
	case err != nil:
		httpapi.Fail(w, r, err)
	default:
		seeOther(w, r, "/c/"+tenant.Slug+"/keys")
	}
}
