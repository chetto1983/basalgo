package billing

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/web"
)

// account is the company's row.
type account struct {
	Customer          *string
	Plan, Status      string
	PeriodEnd, EndsAt *time.Time
	TrialUsed         bool
}

// Subscribed reports whether there is something to manage at Stripe.
func (a account) Subscribed() bool { return a.Status != "" }

type offer struct {
	Plan

	Price            string
	Current, OnTrial bool
}

type view struct {
	Company *auth.Tenant
	Account account
	Offers  []offer
	Problem string
}

func (h handler) show(w http.ResponseWriter, r *http.Request) {
	// Back from paying: the page must show the new plan, and the webhook may still be on its way.
	if r.URL.Query().Has("paid") {
		if err := h.sync(r.Context(), auth.From(r.Context()).Tenant.ID); err != nil && !db.IsNoRows(err) {
			slog.Error("sync after checkout", "error", err)
		}
	}
	h.render(w, r, http.StatusOK, "")
}

const silent = "Our payment provider does not answer. Try again in a few minutes."

func (h handler) render(w http.ResponseWriter, r *http.Request, status int, problem string) {
	v := view{Company: auth.From(r.Context()).Tenant, Problem: problem}
	var err error
	if v.Account, err = h.account(r.Context()); err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	prices, err := h.seller.prices(r.Context())
	if err != nil {
		slog.Error("read prices", "error", err)
		v.Problem = silent
	}
	for _, p := range Plans {
		v.Offers = append(v.Offers, offer{
			Plan: p, Price: prices[p.Key], Current: p.Key == planOf(v.Account.Plan).Key,
			OnTrial: p.TrialDays > 0 && !v.Account.TrialUsed,
		})
	}
	web.Render(w, r, status, h.page, v)
}

func (h handler) account(ctx context.Context) (a account, err error) {
	err = auth.InTx(ctx, h.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT customer_id, plan, status, period_end, ends_at, trial_used FROM billing.companies WHERE tenant_id = $1`, auth.From(ctx).Tenant.ID).
			Scan(&a.Customer, &a.Plan, &a.Status, &a.PeriodEnd, &a.EndsAt, &a.TrialUsed)
	})
	if db.IsNoRows(err) {
		return account{Plan: Plans[0].Key}, nil
	}
	return a, err
}

func (h handler) checkout(w http.ResponseWriter, r *http.Request) {
	plan := planOf(r.PostFormValue("plan"))
	if plan.Key == Plans[0].Key {
		h.render(w, r, http.StatusUnprocessableEntity, "Choose a plan.")
		return
	}
	a, err := h.account(r.Context())
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	// A second checkout would be a second subscription, so a plan is changed at the portal.
	if a.Subscribed() {
		h.portal(w, r)
		return
	}
	customerID, err := h.customer(r.Context(), a)
	if err != nil {
		h.failed(w, r, err)
		return
	}
	to, err := h.seller.checkout(r.Context(), customerID, plan, plan.TrialDays > 0 && !a.TrialUsed, h.back(r))
	h.leave(w, r, to, err)
}

// customer returns the company's customer at Stripe, and creates it the first time.
func (h handler) customer(ctx context.Context, a account) (string, error) {
	if a.Customer != nil {
		return *a.Customer, nil
	}
	tenantID := auth.From(ctx).Tenant.ID
	id, err := h.seller.newCustomer(ctx, tenantID)
	if err != nil {
		return "", err
	}
	return id, auth.InTx(ctx, h.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO billing.companies (tenant_id) VALUES ($1) ON CONFLICT DO NOTHING`, tenantID); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE billing.companies SET customer_id = coalesce(customer_id, $1) WHERE tenant_id = $2 RETURNING customer_id`, id, tenantID).Scan(&id)
	})
}

func (h handler) portal(w http.ResponseWriter, r *http.Request) {
	a, err := h.account(r.Context())
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	if a.Customer == nil {
		h.render(w, r, http.StatusUnprocessableEntity, "Choose a plan first.")
		return
	}
	to, err := h.seller.portal(r.Context(), *a.Customer, h.back(r))
	h.leave(w, r, to, err)
}

func (h handler) back(r *http.Request) string {
	return h.PublicURL + "/c/" + auth.From(r.Context()).Tenant.Slug + "/billing"
}

// leave sends the person to Stripe with a page and not a redirect: our security policy lets
// forms lead only to this server, and browsers apply that to redirects too.
func (h handler) leave(w http.ResponseWriter, r *http.Request, to string, err error) {
	if err != nil {
		h.failed(w, r, err)
		return
	}
	web.Render(w, r, http.StatusOK, h.leaving, to)
}

func (h handler) failed(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("ask Stripe", "route", r.Pattern, "error", err)
	h.render(w, r, http.StatusServiceUnavailable, silent)
}
