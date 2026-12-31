//go:build integration

package modules_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
	"github.com/chetto1983/basalgo/internal/stripetest"
)

// These tests read the list of modules, so a new one is covered the day it is added.
var enabled = must(modules.Enabled(config.Config{DemoEnabled: true, Stripe: stripetest.Config}))

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// openTables hold nothing that belongs to a person or a company, or are read before anyone
// is known. Add one only with that reason.
var openTables = map[string]bool{
	"accounts.sign_ins":   true, // looked up by the hash of a random token, before sign-in
	"accounts.challenges": true, // the same
}

var wildcard = regexp.MustCompile(`\{[^}]+\}`)

// request builds a call to pattern in the company slug, with id for every other wildcard.
func request(pattern, slug, id string) *http.Request {
	method, path, _ := strings.Cut(pattern, " ")
	path = strings.Replace(path, "{company}", slug, 1)
	path = wildcard.ReplaceAllStringFunc(path, func(w string) string {
		if w == "{$}" {
			return ""
		}
		return id
	})
	return httptest.NewRequest(method, path, strings.NewReader(`{}`))
}

func TestOutsidersReachNothing(t *testing.T) {
	pool := dbtest.Open(t, dbtest.Migrated(t, module.Schemas(enabled)...).App)
	api := apitest.New(t, pool, modules.Sessions(pool, nil), apitest.Unlimited{}, enabled...)
	anna := apitest.SignIn(t, api, pool, "anna@example.com")
	slug := anna.CreateCompany(t, "Acme")
	bruno := apitest.SignIn(t, api, pool, "bruno@example.com")
	bruno.CreateCompany(t, "Rival")

	checked := 0
	for _, m := range enabled {
		if m.Routes == nil {
			continue
		}
		for _, route := range m.Routes(module.Deps{Pool: pool, PublicURL: apitest.PublicURL}) {
			if !strings.Contains(route.Pattern, "{company}") {
				continue
			}
			checked++
			id := "00000000-0000-0000-0000-000000000000"
			if rec := bruno.Do(request(route.Pattern, slug, id)); rec.Code != http.StatusNotFound {
				t.Errorf("%s: a member of another company gets %d", route.Pattern, rec.Code)
			}
			if rec := apitest.NewBrowser(api).Do(request(route.Pattern, slug, id)); rec.Code != 401 && rec.Code != 303 {
				t.Errorf("%s: a visitor gets %d", route.Pattern, rec.Code)
			}
		}
	}
	if checked < 9 {
		t.Fatalf("checked only %d routes", checked)
	}
	if anna.Get("/c/"+slug).Code != 200 {
		t.Error("the company's own member is refused, so the checks above prove nothing")
	}
}

// fill leaves a row in every table that belongs to a company. A new table needs a line here:
// the tests that use it fail without.
func fill(t *testing.T, owner *pgxpool.Pool, b *apitest.Browser, slug string) {
	t.Helper()
	company := "/c/" + slug
	b.Post(company+"/invitations", "email", "guest-of-"+slug+"@example.com", "role", "member")
	b.Post(company+"/keys", "name", "key of "+slug, "role", "member")
	b.Post(company+"/webhooks", "url", "https://"+slug+".example.com")
	if _, err := owner.Exec(context.Background(), `
		WITH company AS (SELECT id FROM accounts.tenants WHERE slug = $1),
		     support AS (INSERT INTO accounts.support SELECT c.id, u.id, 'x', now() + interval '1 hour' FROM company c, accounts.users u),
		     sent AS (INSERT INTO webhooks.deliveries (tenant_id, endpoint_id, type, body) SELECT tenant_id, e.id, 'test', $1 FROM webhooks.endpoints e JOIN company c ON c.id = e.tenant_id)
		INSERT INTO billing.companies (tenant_id, customer_id) SELECT id, 'cus_' || $1 FROM company`, slug); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/v1/companies/"+slug+"/pings", strings.NewReader(`{"message":"from `+slug+`"}`))
	r.Header.Set("Idempotency-Key", "first")
	if rec := b.Do(r); rec.Code != http.StatusAccepted {
		t.Fatalf("ping = %d %s", rec.Code, rec.Body)
	}
}

// Handlers can be wrong. What must hold then is Postgres: with one company in scope, or
// nobody, no table shows a row of another.
func TestDatabaseShowsOnlyTheCompanyInScope(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Migrated(t, module.Schemas(enabled)...)
	pool, owner := dbtest.Open(t, d.App), dbtest.Open(t, d.Migrate)
	api := apitest.New(t, pool, modules.Sessions(pool, nil), apitest.Unlimited{}, enabled...)

	for _, name := range []string{"anna", "bruno"} {
		b := apitest.SignIn(t, api, pool, name+"@example.com")
		fill(t, owner, b, b.CreateCompany(t, name))
	}
	id := func(sql string) (id string) {
		t.Helper()
		if err := owner.QueryRow(ctx, sql).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	annaID := id(`SELECT id::text FROM accounts.users WHERE email = 'anna@example.com'`)
	annasTenant := id(`SELECT id::text FROM accounts.tenants WHERE slug = 'anna'`)

	names := []string{"audit"}
	for _, m := range enabled {
		names = append(names, m.Name)
	}
	rows, err := owner.Query(ctx, `
		SELECT n.nspname || '.' || c.relname, c.relrowsecurity OR coalesce('security_invoker=true' = ANY(c.reloptions), false),
		       EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attname = 'tenant_id')
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind IN ('r', 'p', 'v') AND n.nspname = ANY($1) AND c.relname <> 'schema_migrations'`, names)
	if err != nil {
		t.Fatal(err)
	}
	type table struct {
		Name                string
		Protected, Tenanted bool
	}
	tables, err := pgx.CollectRows(rows, pgx.RowToStructByPos[table])
	if err != nil || len(tables) < 6 {
		t.Fatalf("%d tables, %v", len(tables), err)
	}
	for _, table := range tables {
		if openTables[table.Name] {
			continue
		}
		if !table.Protected {
			t.Errorf("%s has no row-level security", table.Name)
			continue
		}
		if n := count(t, pool, auth.Scope{}, table.Name, "true"); n != 0 {
			t.Errorf("%s shows %d rows to nobody", table.Name, n)
		}
		if !table.Tenanted {
			continue
		}
		scope := auth.Scope{UserID: annaID, TenantID: annasTenant}
		if own := count(t, pool, scope, table.Name, "tenant_id = '"+annasTenant+"'"); own == 0 {
			t.Errorf("%s shows anna none of their own rows: fill the table above", table.Name)
		}
		if n := count(t, pool, scope, table.Name, "tenant_id <> '"+annasTenant+"'"); n != 0 {
			t.Errorf("%s shows anna %d rows of another company", table.Name, n)
		}
	}
	for _, name := range []string{"accounts.users", "accounts.tenants", "accounts.sessions"} {
		if n := count(t, pool, auth.Scope{UserID: annaID, TenantID: annasTenant}, name, "true"); n != 1 {
			t.Errorf("%s shows anna %d rows, want only their own", name, n)
		}
	}

	// A row cannot be written into another company either.
	err = auth.Scope{UserID: annaID, TenantID: annasTenant}.InTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO pings.pings (tenant_id, message) VALUES (gen_random_uuid(), 'x')`)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("writing into another company = %v", err)
	}
	// Nor can someone promote themselves in a company that is not in scope.
	err = auth.Scope{UserID: annaID}.InTx(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO accounts.members (tenant_id, user_id, role) VALUES ($1, $2, 'owner')`,
			id(`SELECT id::text FROM accounts.tenants WHERE slug = 'bruno'`), annaID)
		return err
	})
	if err == nil || !strings.Contains(err.Error(), "row-level security") {
		t.Errorf("joining another company = %v", err)
	}
}

func count(t *testing.T, pool *pgxpool.Pool, scope auth.Scope, table, where string) (n int) {
	t.Helper()
	ctx := context.Background()
	err := scope.InTx(ctx, pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE %s`, table, where)).Scan(&n)
	})
	if err != nil {
		t.Fatalf("%s: %v", table, err)
	}
	return n
}
