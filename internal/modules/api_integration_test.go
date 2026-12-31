//go:build integration

package modules_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/apidoc"
	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
)

type product struct {
	t          *testing.T
	api        http.Handler
	app, owner *pgxpool.Pool
}

func start(t *testing.T, all []module.Module) product {
	t.Helper()
	d := dbtest.Migrated(t, module.Schemas(all)...)
	p := product{t: t, app: dbtest.Open(t, d.App), owner: dbtest.Open(t, d.Migrate)}
	p.api = apitest.New(t, p.app, modules.Sessions(p.app, nil), apitest.Unlimited{}, all...)
	return p
}

func (p product) text(sql string, args ...any) (v string) {
	p.t.Helper()
	if err := p.owner.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

// call acts as a program that has key.
func (p product) call(key, method, path, body, idempotencyKey string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+key)
	if idempotencyKey != "" {
		r.Header.Set("Idempotency-Key", idempotencyKey)
	}
	rec := httptest.NewRecorder()
	p.api.ServeHTTP(rec, r)
	return rec.Code, rec.Body.String()
}

func newKey(t *testing.T, b *apitest.Browser, slug, role string) string {
	t.Helper()
	rec := b.Post("/c/"+slug+"/keys", "name", "Warehouse", "role", role)
	key := regexp.MustCompile(`basalgo_[A-Z2-7]{26}`).FindString(rec.Body.String())
	if key == "" {
		t.Fatalf("no key = %d %s", rec.Code, rec.Body)
	}
	return key
}

func TestProgramWorksWithAKey(t *testing.T) {
	p := start(t, enabled)
	anna := apitest.SignIn(t, p.api, p.app, "anna@example.com")
	anna.CreateCompany(t, "Acme")
	apitest.SignIn(t, p.api, p.app, "bruno@example.com").CreateCompany(t, "Rival")
	key := newKey(t, anna, "acme", "member")

	if code, body := p.call(key, "GET", "/v1/companies/acme", "", ""); code != 200 || !strings.Contains(body, `"name":"Acme"`) {
		t.Errorf("company = %d %s", code, body)
	}
	if code, body := p.call(key, "GET", "/v1/companies/acme/members", "", ""); code != 200 || !strings.Contains(body, `"email":"anna@example.com"`) || strings.Contains(body, "bruno") {
		t.Errorf("members = %d %s", code, body)
	}
	for path, want := range map[string]int{"/v1/companies/rival": 404, "/v1/companies/rival/members": 404, "/c/acme": 303, "/account": 303} {
		if code, _ := p.call(key, "GET", path, "", ""); code != want {
			t.Errorf("%s with acme's key = %d, want %d", path, code, want)
		}
	}
	if code, _ := p.call("basalgo_AAAAAAAAAAAAAAAAAAAAAAAAAA", "GET", "/v1/companies/acme", "", ""); code != 401 {
		t.Errorf("an invented key = %d", code)
	}
	if page := anna.Get("/c/acme/keys").Body.String(); strings.Contains(page, key) || !strings.Contains(page, "last used") {
		t.Errorf("the page shows the key again, or not its use: %s", page)
	}
	if p.text(`SELECT count(*)::text FROM accounts.api_keys k WHERE k::text LIKE '%' || $1 || '%'`, key) != "0" {
		t.Error("the database holds the key itself")
	}
	anna.Post("/c/acme/keys/" + p.text(`SELECT id::text FROM accounts.api_keys`) + "/delete")
	if code, _ := p.call(key, "GET", "/v1/companies/acme", "", ""); code != 401 {
		t.Errorf("a deleted key = %d", code)
	}
}

func TestMembersHavePages(t *testing.T) {
	p := start(t, enabled)
	anna := apitest.SignIn(t, p.api, p.app, "anna@example.com")
	anna.CreateCompany(t, "Acme")
	key := newKey(t, anna, "acme", "member")
	if _, err := p.owner.Exec(context.Background(), `
		WITH people AS (INSERT INTO accounts.users (email) SELECT 'p' || n || '@example.com' FROM generate_series(1, 204) n RETURNING id)
		INSERT INTO accounts.members SELECT t.id, people.id, 'member' FROM people, accounts.tenants t`); err != nil {
		t.Fatal(err)
	}
	seen, after := map[string]bool{}, ""
	for pages := 1; ; pages++ {
		code, body := p.call(key, "GET", "/v1/companies/acme/members"+after, "", "")
		var page struct {
			Members []struct{ ID string }
			Next    *string
		}
		if err := json.Unmarshal([]byte(body), &page); err != nil || code != 200 || pages > 3 {
			t.Fatalf("page %d = %d %v", pages, code, err)
		}
		for _, m := range page.Members {
			seen[m.ID] = true
		}
		if page.Next == nil {
			break
		}
		after = "?after=" + *page.Next
	}
	if len(seen) != 205 {
		t.Errorf("%d members in all pages, want 205", len(seen))
	}
	if code, _ := p.call(key, "GET", "/v1/companies/acme/members?after=x", "", ""); code != 400 {
		t.Errorf("after=x = %d", code)
	}
}

func TestRepeatedWriteHappensOnce(t *testing.T) {
	p := start(t, enabled)
	anna := apitest.SignIn(t, p.api, p.app, "anna@example.com")
	anna.CreateCompany(t, "Acme")
	anna.CreateCompany(t, "Rival")
	acme, rival := newKey(t, anna, "acme", "member"), newKey(t, anna, "rival", "member")
	const path, body = "/v1/companies/acme/pings", `{"message":"<once>"}`

	answers := make([]string, 10)
	var all sync.WaitGroup
	for i := range answers {
		all.Go(func() {
			code, body := p.call(acme, "POST", path, body, "order-1")
			answers[i] = fmt.Sprint(code, " ", body)
		})
	}
	all.Wait()
	for _, a := range answers {
		if a != answers[0] || !strings.HasPrefix(a, "202 ") {
			t.Errorf("answers differ: %s and %s", a, answers[0])
		}
	}
	if n := p.text(`SELECT count(*)::text FROM pings.pings`); n != "1" {
		t.Errorf("%s pings after 10 attempts", n)
	}
	if code, body := p.call(acme, "POST", path, `{"message":"other"}`, "order-1"); code != 422 || !strings.Contains(body, "idempotency_key_reused") {
		t.Errorf("the key on another request = %d %s", code, body)
	}
	if code, _ := p.call(rival, "POST", "/v1/companies/rival/pings", body, "order-1"); code != 202 {
		t.Errorf("the same key in another company = %d", code)
	}
	for bad, want := range map[string]int{strings.Repeat("x", 256): 400, "è": 400, "": 202} {
		if code, _ := p.call(acme, "POST", path, body, bad); code != want {
			t.Errorf("key %q = %d", bad, code)
		}
	}
	// A failure is not an answer to keep.
	if _, err := p.owner.Exec(context.Background(), `REVOKE INSERT ON river.river_job FROM basalgo_app`); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.call(acme, "POST", path, body, "order-2"); code != 500 {
		t.Errorf("without the queue = %d", code)
	}
	if _, err := p.owner.Exec(context.Background(), `GRANT INSERT ON river.river_job TO basalgo_app`); err != nil {
		t.Fatal(err)
	}
	if code, _ := p.call(acme, "POST", path, body, "order-2"); code != 202 {
		t.Errorf("after the failure = %d", code)
	}
}

func TestContractDescribesEveryRoute(t *testing.T) {
	doc, err := apidoc.Join(enabled, apitest.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	described := map[string]bool{}
	for path, item := range doc["paths"].(map[string]any) {
		for method := range item.(map[string]any) {
			if method != "parameters" {
				described[strings.ToUpper(method)+" "+path] = true
			}
		}
	}
	for _, m := range enabled {
		if m.Routes == nil {
			continue
		}
		for _, route := range m.Routes(module.Deps{PublicURL: apitest.PublicURL}) {
			if strings.Contains(route.Pattern, " /v1/companies/") && !described[route.Pattern] {
				t.Errorf("%s is not in the openapi.json of %s", route.Pattern, m.Name)
			}
			delete(described, route.Pattern)
		}
	}
	for pattern := range described {
		t.Errorf("openapi.json describes %s, which does not exist", pattern)
	}
}
