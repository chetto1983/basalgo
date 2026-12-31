//go:build integration

package modules_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
	"github.com/chetto1983/basalgo/internal/stripetest"
)

// tenanted counts the rows of a company in every table that has some, whichever module owns it.
func tenanted(t *testing.T, owner *pgxpool.Pool, tenant string) map[string]int {
	t.Helper()
	ctx := context.Background()
	rows, err := owner.Query(ctx, `
		SELECT table_schema || '.' || table_name FROM information_schema.columns JOIN information_schema.tables USING (table_schema, table_name)
		WHERE column_name = 'tenant_id' AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	found := map[string]int{}
	for _, name := range names {
		var n int
		if err := owner.QueryRow(ctx, `SELECT count(*) FROM `+name+` WHERE tenant_id = $1`, tenant).Scan(&n); err != nil {
			t.Fatal(err)
		}
		found[name] = n
	}
	return found
}

func TestCompanyLeavesWithItsDataAndNothingStays(t *testing.T) {
	ctx := context.Background()
	stripe := stripetest.New(t)
	all := must(modules.Enabled(config.Config{DemoEnabled: true, Stripe: stripe.Config}))
	d := dbtest.Migrated(t, module.Schemas(all)...)
	pool, owner := dbtest.Open(t, d.App), dbtest.Open(t, d.Migrate)
	api := apitest.New(t, pool, modules.Sessions(pool, nil), apitest.Unlimited{}, all...)
	text := func(sql string, args ...any) (v string) {
		t.Helper()
		if err := owner.QueryRow(ctx, sql, args...).Scan(&v); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return v
	}
	// Anna owns both companies, so that row-level security alone would mix them.
	anna := apitest.SignIn(t, api, pool, "anna@example.com")
	tenants := map[string]string{}
	for _, name := range []string{"Acme", "Rival"} {
		slug := anna.CreateCompany(t, name)
		tenants[slug] = text(`SELECT id::text FROM accounts.tenants WHERE slug = $1`, slug)
		anna.Post("/c/"+slug+"/invitations", "email", "guest-of-"+slug+"@example.com", "role", "member")
		anna.Do(httptest.NewRequest("POST", "/v1/companies/"+slug+"/pings", strings.NewReader(`{"message":"from `+slug+`"}`)))
		if _, err := owner.Exec(ctx, `INSERT INTO billing.companies (tenant_id, customer_id) VALUES ($1, 'cus_' || $2)`, tenants[slug], slug); err != nil {
			t.Fatal(err)
		}
		if _, err := owner.Exec(ctx, `INSERT INTO accounts.support SELECT $1, id, 'x', now() + interval '1 hour' FROM accounts.users`, tenants[slug]); err != nil {
			t.Fatal(err)
		}
	}

	rec := anna.Post("/c/acme/export")
	archive, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil || rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Disposition"), "acme-") {
		t.Fatalf("export = %d %v %v", rec.Code, rec.Header(), err)
	}
	files := map[string]string{}
	for _, f := range archive.File {
		var rows []map[string]any
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(r).Decode(&rows); err != nil {
			t.Errorf("%s: %v", f.Name, err)
		}
		raw, _ := json.Marshal(rows)
		files[strings.TrimSuffix(f.Name, ".json")] = string(raw)
	}
	for table, n := range tenanted(t, owner, tenants["acme"]) {
		got, ok := files[strings.ReplaceAll(table, ".", "/")]
		if n == 0 || !ok || got == "[]" {
			t.Errorf("%s: %d rows, exported as %q: fill the table above", table, n, got)
		}
	}
	whole := ""
	for _, file := range files {
		whole += file
	}
	for _, want := range []string{"from acme", "anna@example.com", "guest-of-acme", `"Acme"`, "exported the company"} {
		if !strings.Contains(whole, want) {
			t.Errorf("the export lacks %q: %s", want, whole)
		}
	}
	if strings.Contains(strings.ToLower(whole), "rival") {
		t.Errorf("the export has rows of another company: %s", whole)
	}

	if rec := anna.Post("/c/acme/delete", "name", "acme"); rec.Code != 422 {
		t.Errorf("deletion without the right name = %d", rec.Code)
	}
	anna.Post("/c/acme/delete", "name", "Acme")
	if page := anna.Get("/c/acme").Body.String(); !strings.Contains(page, "will be deleted on") {
		t.Error("the page does not say that the company will be deleted")
	}
	anna.Post("/c/acme/keep")
	if text(`SELECT count(delete_after)::text FROM accounts.tenants`) != "0" {
		t.Error("the owner could not change their mind")
	}
	anna.Post("/c/acme/delete", "name", "Acme")
	if _, err := pool.Exec(ctx, `SELECT accounts.erase($1)`, tenants["acme"]); err == nil || !strings.Contains(err.Error(), "not to be deleted") {
		t.Errorf("Postgres let the application delete a company early: %v", err)
	}
	if _, err := owner.Exec(ctx, `UPDATE accounts.tenants SET delete_after = now() WHERE slug = 'acme'`); err != nil {
		t.Fatal(err)
	}
	anna.Post("/c/acme/keep") // too late

	before := tenanted(t, owner, tenants["rival"])
	workers := river.NewWorkers()
	mail.AddWorker(workers, must(mail.New("smtp://localhost:1", "x@example.com"))) // nobody listens: the letters stay in the queue
	var periodic []*river.PeriodicJob
	for _, m := range all {
		if m.Jobs != nil {
			m.Jobs(workers, pool)
		}
		if m.Name == "accounts" {
			periodic = m.Periodic
		}
	}
	client, err := jobs.NewWorker(pool, workers, periodic, 4, time.Second, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Stop(ctx) }()
	for deadline := time.Now().Add(15 * time.Second); text(`SELECT count(*)::text FROM accounts.tenants`) != "1"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not deleted: %s", text(`SELECT coalesce(string_agg(kind || ' ' || state || ' ' || errors::text, '; '), '') FROM river.river_job WHERE kind LIKE 'accounts.%'`))
		}
	}
	for table, n := range tenanted(t, owner, tenants["acme"]) {
		if n != 0 {
			t.Errorf("%s keeps %d rows", table, n)
		}
	}
	for table, n := range tenanted(t, owner, tenants["rival"]) {
		if n != before[table] {
			t.Errorf("%s of another company went from %d rows to %d", table, before[table], n)
		}
	}
	if got := stripe.Deleted(); !slices.Equal(got, []string{"cus_acme"}) {
		t.Errorf("customers deleted at Stripe = %v", got)
	}
	if text(`SELECT count(*)::text FROM river.river_job WHERE args->>'subject' = 'Acme was deleted' AND args->>'to' = 'anna@example.com'`) != "1" {
		t.Error("the owner was not told")
	}
	if code := anna.Get("/c/acme").Code; code != 404 {
		t.Errorf("the deleted company = %d", code)
	}
}

// accounts.erase deletes tables in no particular order.
func TestReferencesBetweenACompanysTablesCascade(t *testing.T) {
	owner := dbtest.Open(t, dbtest.Migrated(t, module.Schemas(enabled)...).Migrate)
	var wrong *string
	if err := owner.QueryRow(context.Background(), `
		SELECT string_agg(c.conrelid::regclass || '.' || c.conname, ', ') FROM pg_constraint c
		WHERE c.contype = 'f' AND c.confdeltype <> 'c'
		  AND EXISTS (SELECT FROM pg_attribute a WHERE a.attrelid = c.confrelid AND a.attname = 'tenant_id')`).Scan(&wrong); err != nil {
		t.Fatal(err)
	}
	if wrong != nil {
		t.Errorf("without ON DELETE CASCADE: %s", *wrong)
	}
}
