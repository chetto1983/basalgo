//go:build integration

// Package apitest drives a module's routes behind the real HTTP layer.
package apitest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/module"
)

// PublicURL is the address the routes believe they are served from.
const PublicURL = "http://localhost:8080"

// Unlimited is a Limiter that allows everything.
type Unlimited struct{}

// Allow implements httpapi.Limiter.
func (Unlimited) Allow(context.Context, limit.Rule, string) (bool, error) { return true, nil }

// New serves the modules' routes on pool.
func New(t *testing.T, pool *pgxpool.Pool, sessions httpapi.Authenticator, limits httpapi.Limiter, modules ...module.Module) http.Handler {
	t.Helper()
	queue, err := jobs.NewInserter(pool)
	if err != nil {
		t.Fatal(err)
	}
	var routes []httpapi.Route
	for _, m := range modules {
		if m.Routes == nil {
			continue
		}
		routes = append(routes, m.Routes(module.Deps{Pool: pool, Queue: queue, Limits: limits, PublicURL: PublicURL})...)
	}
	h, err := httpapi.New(httpapi.Config{Routes: routes, MaxInFlight: 8, Metrics: prometheus.NewRegistry(),
		Sessions: sessions, Limits: limits, SessionCookie: "session"})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Browser keeps cookies between requests, as a person's browser does.
type Browser struct {
	API     http.Handler
	Cookies map[string]string
}

// NewBrowser returns a browser with no cookies.
func NewBrowser(api http.Handler) *Browser { return &Browser{API: api, Cookies: map[string]string{}} }

// Get opens a page.
func (b *Browser) Get(path string) *httptest.ResponseRecorder {
	return b.Do(httptest.NewRequest(http.MethodGet, path, nil))
}

// Post submits a form given as name, value pairs.
func (b *Browser) Post(path string, fields ...string) *httptest.ResponseRecorder {
	form := url.Values{}
	for i := 0; i+1 < len(fields); i += 2 {
		form.Set(fields[i], fields[i+1])
	}
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.Do(r)
}

// Do sends r with the browser's cookies and stores the new ones.
func (b *Browser) Do(r *http.Request) *httptest.ResponseRecorder {
	for name, value := range b.Cookies {
		r.AddCookie(&http.Cookie{Name: name, Value: value}) //nolint:gosec // a request cookie has no attributes
	}
	rec := httptest.NewRecorder()
	b.API.ServeHTTP(rec, r)
	for _, c := range rec.Result().Cookies() {
		if c.MaxAge < 0 {
			delete(b.Cookies, c.Name)
		} else {
			b.Cookies[c.Name] = c.Value
		}
	}
	return rec
}

// Code reads the last sign-in code sent to email from the job queue.
func Code(t *testing.T, pool *pgxpool.Pool, email string) string {
	t.Helper()
	var subject string
	if err := pool.QueryRow(context.Background(), `
		SELECT args->>'subject' FROM river.river_job
		WHERE kind = 'mail.send' AND args->>'to' = $1 AND args->>'subject' LIKE '% code' ORDER BY id DESC LIMIT 1`,
		email).Scan(&subject); err != nil {
		t.Fatalf("no code for %s: %v", email, err)
	}
	return subject[:4] + subject[5:9]
}

// SignIn signs email in through the pages.
func SignIn(t *testing.T, api http.Handler, pool *pgxpool.Pool, email string) *Browser {
	t.Helper()
	b := NewBrowser(api)
	if rec := b.Post("/login", "email", email); rec.Code != http.StatusSeeOther {
		t.Fatalf("ask for a code = %d %s", rec.Code, rec.Body)
	}
	if rec := b.Post("/login/code", "code", Code(t, pool, email)); rec.Code != http.StatusSeeOther || b.Cookies["session"] == "" {
		t.Fatalf("use the code = %d %s", rec.Code, rec.Body)
	}
	return b
}

// CreateCompany returns the slug of a new company owned by b.
func (b *Browser) CreateCompany(t *testing.T, name string) string {
	t.Helper()
	rec := b.Post("/companies", "name", name)
	slug, ok := strings.CutPrefix(rec.Header().Get("Location"), "/c/")
	if rec.Code != http.StatusSeeOther || !ok {
		t.Fatalf("create company = %d %s", rec.Code, rec.Body)
	}
	return slug
}
