package webhooks

import (
	"context"
	"fmt"
	"html/template"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/netguard"
	"github.com/chetto1983/basalgo/internal/web"
)

const maxEndpoints = 5

type handler struct {
	module.Deps
	allowPrivate bool
	page         *template.Template
}

type endpoint struct {
	ID, URL    string
	CreatedAt  time.Time
	DisabledAt *time.Time
}

type sent struct {
	ID, Type, URL, State, Result string
	Attempts                     int
	CreatedAt                    time.Time
}

type view struct {
	Company   *auth.Tenant
	Endpoints []endpoint
	Sent      []sent
	// Secret is shown once, right after the creation of the address.
	Secret, Problem string
}

func (v view) CanManage() bool { return v.Company.Role.Includes(auth.Admin) }

func (h handler) show(w http.ResponseWriter, r *http.Request) { h.render(w, r, http.StatusOK, view{}) }

func (h handler) render(w http.ResponseWriter, r *http.Request, status int, v view) {
	v.Company = auth.From(r.Context()).Tenant
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(r.Context(), `
			SELECT id::text, url, created_at, disabled_at FROM webhooks.endpoints WHERE tenant_id = $1 ORDER BY created_at`, v.Company.ID)
		if err != nil {
			return err
		}
		if v.Endpoints, err = pgx.CollectRows(rows, pgx.RowToStructByPos[endpoint]); err != nil {
			return err
		}
		rows, err = tx.Query(r.Context(), `
			SELECT d.id::text, d.type, e.url, d.state, d.result, d.attempts, d.created_at
			FROM webhooks.deliveries d JOIN webhooks.endpoints e ON e.id = d.endpoint_id
			WHERE d.tenant_id = $1 ORDER BY d.created_at DESC LIMIT 50`, v.Company.ID)
		if err != nil {
			return err
		}
		v.Sent, err = pgx.CollectRows(rows, pgx.RowToStructByPos[sent])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.page, v)
}

func (h handler) create(w http.ResponseWriter, r *http.Request) {
	refuse := func(why string) { h.render(w, r, http.StatusUnprocessableEntity, view{Problem: why}) }
	address, ok := h.parse(r.PostFormValue("url"))
	if !ok {
		refuse("Enter a public address that starts with https://, without a user name.")
		return
	}
	secret, created := newSecret(), false
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(r.Context(), `
			INSERT INTO webhooks.endpoints (tenant_id, url, secret)
			SELECT $1, $2, $3 WHERE (SELECT count(*) FROM webhooks.endpoints WHERE tenant_id = $1) < $4`,
			auth.From(r.Context()).Tenant.ID, address, secret, maxEndpoints)
		if created = err == nil && tag.RowsAffected() == 1; !created {
			return err
		}
		return audit.Record(r.Context(), tx, "webhook.create", "added a webhook to "+address)
	})
	switch {
	case err != nil:
		httpapi.Fail(w, r, err)
	case !created:
		refuse(fmt.Sprintf("A company can have %d addresses. Delete one first.", maxEndpoints))
	default:
		h.render(w, r, http.StatusOK, view{Secret: secret})
	}
}

// parse refuses at once what the worker would refuse later. Names are checked only there.
func (h handler) parse(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 500 || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
		return "", false
	}
	if h.allowPrivate {
		return u.String(), u.Scheme == "https" || u.Scheme == "http"
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil {
		if _, blocked := netguard.Classify(ip); blocked {
			return "", false
		}
	}
	return u.String(), u.Scheme == "https"
}

// act runs fn on the row that the path names, and goes back to the page.
func (h handler) act(w http.ResponseWriter, r *http.Request, fn func(ctx context.Context, tx pgx.Tx, id, tenantID string) error) {
	id, tenant := r.PathValue("id"), auth.From(r.Context()).Tenant
	err := pgx.ErrNoRows
	if auth.IsUUID(id) {
		err = auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error { return fn(r.Context(), tx, id, tenant.ID) })
	}
	switch {
	case db.IsNoRows(err):
		httpapi.WriteError(w, r, http.StatusNotFound, "not_found", "This no longer exists.")
	case err != nil:
		httpapi.Fail(w, r, err)
	default:
		http.Redirect(w, r, "/c/"+tenant.Slug+"/webhooks", http.StatusSeeOther)
	}
}

func (h handler) test(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, func(ctx context.Context, tx pgx.Tx, id, _ string) error {
		return publish(ctx, tx, h.Queue, "test", map[string]string{"message": "It works."}, id)
	})
}

func (h handler) enable(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, func(ctx context.Context, tx pgx.Tx, id, tenantID string) error {
		var address string
		if err := tx.QueryRow(ctx, `UPDATE webhooks.endpoints SET disabled_at = NULL WHERE id = $1 AND tenant_id = $2 RETURNING url`, id, tenantID).Scan(&address); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "webhook.enable", "turned on the webhook to "+address)
	})
}

func (h handler) remove(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, func(ctx context.Context, tx pgx.Tx, id, tenantID string) error {
		var address string
		if err := tx.QueryRow(ctx, `DELETE FROM webhooks.endpoints WHERE id = $1 AND tenant_id = $2 RETURNING url`, id, tenantID).Scan(&address); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "webhook.delete", "deleted the webhook to "+address)
	})
}

// repeat sends a finished message again, with the same ID.
func (h handler) repeat(w http.ResponseWriter, r *http.Request) {
	h.act(w, r, func(ctx context.Context, tx pgx.Tx, id, tenantID string) error {
		if err := tx.QueryRow(ctx, `
			UPDATE webhooks.deliveries SET state = 'waiting', attempts = 0, finished_at = NULL
			WHERE id = $1 AND tenant_id = $2 AND state <> 'waiting' RETURNING id::text`, id, tenantID).Scan(&id); err != nil {
			return err
		}
		_, err := h.Queue.InsertTx(ctx, tx, deliverArgs{TenantID: tenantID, DeliveryID: id}, nil)
		return err
	})
}
