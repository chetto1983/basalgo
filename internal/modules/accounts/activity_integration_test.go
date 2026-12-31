//go:build integration

package accounts_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/auth"
)

func TestActivityTellsWhoDidWhat(t *testing.T) {
	s := newStack(t)
	anna := s.signIn("anna@example.com")
	slug := anna.CreateCompany(t, "Acme")
	company := "/c/" + slug
	bruno := s.join(anna, slug, "bruno@example.com", "member")
	brunoPath := company + "/members/" + s.userID("bruno@example.com")
	if rec := bruno.Get(company + "/activity"); rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Errorf("a member reads the activity = %d", rec.Code)
	}
	anna.Post(brunoPath+"/role", "role", "admin")
	anna.Post(brunoPath+"/role", "role", "admin") // changes nothing, so it leaves no trace
	anna.Post(company+"/name", "name", "Acme & Sons")
	bruno.Post(company + "/leave")
	anna.Post(company + "/leave") // refused: the last owner
	anna.Post(company+"/invitations", "email", "carla@example.com", "role", "member")
	anna.Post(company + "/invitations/" + s.text(`SELECT id::text FROM accounts.invitations`) + "/cancel")
	s.join(anna, slug, "dario@example.com", "member")
	anna.Post(company + "/members/" + s.userID("dario@example.com") + "/remove")

	want := []string{
		"anna created Acme",
		"anna invited bruno as member",
		"bruno joined as member",
		"anna changed bruno from member to admin",
		"anna renamed the company to Acme & Sons",
		"bruno left",
		"anna invited carla as member",
		"anna cancelled the invitation to carla",
		"anna invited dario as member",
		"dario joined as member",
		"anna removed dario",
	}
	got := strings.Split(s.text(`SELECT string_agg(replace(actor || ' ' || summary, '@example.com', ''), E'\n' ORDER BY id) FROM audit.events`), "\n")
	if !slices.Equal(got, want) {
		t.Errorf("activity:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if page := anna.Get(company + "/activity").Body.String(); !strings.Contains(page, "removed dario@example.com") {
		t.Errorf("the page shows no activity: %s", page)
	}
}

func TestActivityHasPages(t *testing.T) {
	s := newStack(t)
	anna := s.signIn("anna@example.com")
	path := "/c/" + anna.CreateCompany(t, "Acme") + "/activity"
	s.exec(`INSERT INTO audit.events (tenant_id, actor, action, summary) SELECT id, 'x', 'x', 'event ' || n FROM accounts.tenants, generate_series(1, 120) n`)
	first := anna.Get(path).Body.String()
	_, after, more := strings.Cut(first, path+"?before=")
	if !more || !strings.Contains(first, "event 120<") || strings.Contains(first, "created Acme") {
		t.Fatalf("first page: %s", first)
	}
	older, _, _ := strings.Cut(after, `"`)
	if second := anna.Get(path + "?before=" + older).Body.String(); !strings.Contains(second, "event 20<") ||
		!strings.Contains(second, "created Acme") || strings.Contains(second, "event 21<") || strings.Contains(second, "?before=") {
		t.Errorf("second page: %s", second)
	}
	if rec := anna.Get(path + "?before=x"); rec.Code != http.StatusNotFound {
		t.Errorf("a page that is not a number = %d", rec.Code)
	}
}

// Whoever takes over the application must not be able to hide it.
func TestActivityCannotBeRewritten(t *testing.T) {
	s := newStack(t)
	b := apitest.SignIn(t, s.api, s.app, "anna@example.com")
	b.CreateCompany(t, "Acme")
	scope := auth.Scope{TenantID: s.text(`SELECT id::text FROM accounts.tenants`)}
	for _, sql := range []string{
		`UPDATE audit.events SET actor = 'bruno@example.com'`,
		`DELETE FROM audit.events`,
		`TRUNCATE audit.events`,
		`INSERT INTO audit.events (tenant_id, at, actor, action, summary) SELECT tenant_id, now() - interval '1 year', 'x', 'x', 'x' FROM audit.events`,
	} {
		err := scope.InTx(context.Background(), s.app, func(tx pgx.Tx) error {
			_, err := tx.Exec(context.Background(), sql)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s = %v", sql, err)
		}
	}
}
