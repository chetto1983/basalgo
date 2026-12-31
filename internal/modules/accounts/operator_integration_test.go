//go:build integration

package accounts_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/modules/accounts"
)

func TestOperatorReadsForAWhileAndLeavesATrace(t *testing.T) {
	s := newStack(t)
	sessions := accounts.Sessions{Pool: s.app, Operators: []string{"op@example.com"}}
	s.api = apitest.New(t, s.app, sessions, apitest.Unlimited{}, accounts.Module(accounts.Options{}))
	anna, op := s.signIn("anna@example.com"), s.signIn("op@example.com")
	company := "/c/" + anna.CreateCompany(t, "Acme")
	s.signIn("bruno@example.com").CreateCompany(t, "Rival 100%")
	open := "/operator/companies/" + s.text(`SELECT id::text FROM accounts.tenants WHERE slug = 'acme'`) + "/support"

	if code := anna.Get("/operator").Code; code != 404 {
		t.Errorf("a customer opens the operator's page = %d", code)
	}
	if code := anna.Post(open, "reason", "x").Code; code != 404 {
		t.Errorf("a customer opens a support access = %d", code)
	}
	if strings.Contains(anna.Get("/").Body.String(), `href="/operator"`) || !strings.Contains(op.Get("/").Body.String(), `href="/operator"`) {
		t.Error("the link to the operator's page is shown to the wrong people")
	}
	for search, want := range map[string]string{"": "Acme Rival", "ACM": "Acme", "anna@example.com": "Acme", "anna@": "", "%": "Rival"} {
		page, got := op.Get("/operator?search="+strings.ReplaceAll(search, "%", "%25")).Body.String(), []string{}
		for _, name := range []string{"Acme", "Rival"} {
			if strings.Contains(page, `<span class="who">`+name) {
				got = append(got, name)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("search %q finds %v, want %q", search, got, want)
		}
	}

	if code := op.Get(company).Code; code != 404 {
		t.Errorf("an operator reads a company without opening it = %d", code)
	}
	if code := op.Post(open, "reason", " ").Code; code != 422 {
		t.Errorf("access without a reason = %d", code)
	}
	if to := op.Post(open, "reason", "ticket 42").Header().Get("Location"); to != company {
		t.Fatalf("open = %q", to)
	}
	page := op.Get(company).Body.String()
	if !strings.Contains(page, "you can read, not change") || strings.Contains(page, "<form method=\"post\" action=\"/c/") {
		t.Errorf("the page offers changes to support: %s", page)
	}
	if code := op.Get(company + "/activity").Code; code != 200 {
		t.Errorf("activity = %d", code)
	}
	for _, path := range []string{"/name", "/leave", "/export", "/delete", "/invitations"} {
		if code := op.Post(company+path, "name", "Acme", "email", "x@example.com", "role", "admin").Code; code != 403 {
			t.Errorf("support posts to %s = %d", path, code)
		}
	}
	if page := anna.Get(company + "/activity").Body.String(); !strings.Contains(page, "op@example.com") || !strings.Contains(page, "ticket 42") {
		t.Errorf("the company does not see who looked: %s", page)
	}

	// The HTTP layer can be wrong. The transaction cannot write either.
	ctx := context.Background()
	p, err := sessions.Authenticate(ctx, op.Cookies["session"], "acme")
	if err != nil || p.Tenant == nil || p.Tenant.Role != auth.Support {
		t.Fatalf("principal = %+v, %v", p, err)
	}
	err = auth.InTx(auth.With(ctx, p), s.app, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE accounts.tenants SET name = 'x'`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("support writes = %v", err)
	}

	fired := accounts.Sessions{Pool: s.app}
	if p, err := fired.Authenticate(ctx, op.Cookies["session"], "acme"); err != nil || p.Tenant != nil {
		t.Errorf("who is no longer an operator keeps the access: %+v, %v", p, err)
	}
	s.exec(`UPDATE accounts.support SET expires_at = now()`)
	if code := op.Get(company).Code; code != 404 {
		t.Errorf("after the hour = %d", code)
	}
	op.Post(open, "reason", "again")
	op.Post(open + "/close")
	if code := op.Get(company).Code; code != 404 {
		t.Errorf("after closing = %d", code)
	}
}

func TestPersonDeletesTheirAccount(t *testing.T) {
	s := newStack(t)
	anna := s.signIn("anna@example.com")
	slug := anna.CreateCompany(t, "Acme")
	bruno := s.join(anna, slug, "bruno@example.com", "member")

	if rec := anna.Post("/account/delete", "email", "bruno@example.com"); rec.Code != 422 {
		t.Errorf("without the right address = %d", rec.Code)
	}
	if rec := anna.Post("/account/delete", "email", "anna@example.com"); rec.Code != 422 || !strings.Contains(rec.Body.String(), "only owner of Acme") {
		t.Errorf("the only owner leaves = %d %s", rec.Code, rec.Body)
	}
	// A colleague is visible to the application, but only the person can be deleted.
	scope := auth.Scope{UserID: s.userID("anna@example.com"), TenantID: s.text(`SELECT id::text FROM accounts.tenants`)}
	if err := scope.InTx(context.Background(), s.app, func(tx pgx.Tx) error {
		tag, err := tx.Exec(context.Background(), `DELETE FROM accounts.users WHERE email = 'bruno@example.com'`)
		if tag.RowsAffected() != 0 {
			t.Error("anna deleted bruno")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if rec := bruno.Post("/account/delete", "email", "Bruno@example.com"); rec.Header().Get("Location") != "/login" || bruno.Cookies["session"] != "" {
		t.Fatalf("delete = %d %s", rec.Code, rec.Body)
	}
	if got := s.text(`SELECT (SELECT string_agg(email, ',') FROM accounts.users) || ' ' || (SELECT count(*) FROM accounts.members) || ' ' || (SELECT count(*) FROM accounts.sessions)`); got != "anna@example.com 1 1" {
		t.Errorf("left = %s", got)
	}
	if page := anna.Get("/c/" + slug + "/activity").Body.String(); !strings.Contains(page, "bruno@example.com deleted their account") {
		t.Errorf("no trace: %s", page)
	}
	anna.Post("/c/"+slug+"/delete", "name", "Acme")
	if rec := anna.Post("/account/delete", "email", "anna@example.com"); rec.Header().Get("Location") != "/login" {
		t.Errorf("the owner of a company that is ending = %d %s", rec.Code, rec.Body)
	}
}
