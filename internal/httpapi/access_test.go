package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/limit"
)

// people is an Authenticator where the token is the role held in company "acme".
type people struct{}

func (people) Authenticate(_ context.Context, token, slug string) (*auth.Principal, error) {
	if token == "expired" {
		return nil, nil
	}
	p := &auth.Principal{UserID: token, Operator: token == "operator" || token == "support"}
	if slug == "acme" && token != "stranger" {
		p.Tenant = &auth.Tenant{Slug: slug, Role: auth.Role(token)}
	}
	return p, nil
}

func (p people) AuthenticateKey(ctx context.Context, key, slug string) (*auth.Principal, error) {
	found, err := p.Authenticate(ctx, key, slug)
	if found != nil {
		found.UserID, found.KeyID = "", key
	}
	return found, err
}

func TestKeys(t *testing.T) {
	h := newServer(t, 4, prometheus.NewRegistry(),
		Route{Pattern: "GET /c/{company}", Access: Member, Handler: ok},
		Route{Pattern: "GET /v1/me", Access: SignedIn, Handler: ok},
		Route{Pattern: "GET /v1/companies/{company}/admin", Access: Admin, Handler: ok})
	for _, tc := range []struct {
		header, path string
		want         int
	}{
		{"Bearer admin", "/v1/companies/acme/admin", 204},
		{"bearer admin", "/v1/companies/acme/admin", 204},
		{"Bearer member", "/v1/companies/acme/admin", 403},
		{"Bearer admin", "/v1/companies/other/admin", 404},
		{"Bearer expired", "/v1/companies/acme/admin", 401},
		{"Basic admin", "/v1/companies/acme/admin", 401},
		{"Bearer admin", "/v1/me", 401},
		{"Bearer admin", "/c/acme", 303}, // pages are for people
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Header.Set("Authorization", tc.header)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Errorf("%q on %s = %d, want %d", tc.header, tc.path, rec.Code, tc.want)
		}
	}
}

// limits refuses the rule it names, or is down.
type limits struct {
	refuse string
	down   bool
}

func (l *limits) Allow(_ context.Context, rule limit.Rule, _ string) (bool, error) {
	if l.down {
		return false, limit.ErrUnavailable
	}
	return rule.Name != l.refuse, nil
}

func ok(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }

func TestWhoMayCall(t *testing.T) {
	h := newServer(t, 4, prometheus.NewRegistry(),
		Route{Pattern: "GET /public", Access: Public, Handler: ok},
		Route{Pattern: "GET /me", Access: SignedIn, Handler: ok},
		Route{Pattern: "GET /v1/companies/{company}/member", Access: Member, Handler: ok},
		Route{Pattern: "GET /v1/companies/{company}/admin", Access: Admin, Handler: ok},
		Route{Pattern: "GET /v1/companies/{company}/owner", Access: Owner, Handler: ok},
		Route{Pattern: "POST /v1/companies/{company}/change", Access: Member, Handler: ok},
		Route{Pattern: "GET /operator", Access: Operator, Handler: ok})
	const acme, other = "/v1/companies/acme/", "/v1/companies/other/"
	for _, tc := range []struct {
		token, path string
		want        int
	}{
		{"", "/public", 204},
		{"", "/me", 303},
		{"expired", "/me", 303},
		{"stranger", "/me", 204},
		{"", acme + "member", 401},
		{"expired", acme + "member", 401},
		{"stranger", acme + "member", 404},
		{"owner", other + "owner", 404},
		{"member", acme + "member", 204},
		{"member", acme + "admin", 403},
		{"admin", acme + "admin", 204},
		{"admin", acme + "owner", 403},
		{"owner", acme + "member", 204},
		{"owner", acme + "owner", 204},
		{"owner", "/operator", 404},
		{"", "/operator", 303},
		{"operator", "/operator", 204},
		{"support", acme + "member", 204},
		{"support", acme + "admin", 204},
		{"support", acme + "owner", 403},
		{"support", "POST " + acme + "change", 403},
		{"member", "POST " + acme + "change", 204},
	} {
		method, path, ok := strings.Cut(tc.path, " ")
		if !ok {
			method, path = "GET", tc.path
		}
		r := httptest.NewRequest(method, path, nil)
		if tc.token != "" {
			r.AddCookie(&http.Cookie{Name: "session", Value: tc.token})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Errorf("%q on %s = %d, want %d", tc.token, tc.path, rec.Code, tc.want)
		}
	}
}

func TestRouteWithoutEnforceableAccessStopsTheStart(t *testing.T) {
	for name, route := range map[string]Route{
		"access forgotten":          {Pattern: "GET /x", Handler: ok},
		"role without a company":    {Pattern: "GET /x", Access: Admin, Handler: ok},
		"company open to outsiders": {Pattern: "GET /c/{company}", Access: SignedIn, Handler: ok},
	} {
		if _, err := New(Config{Routes: []Route{route}, MaxInFlight: 1, Metrics: prometheus.NewRegistry()}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestLimits(t *testing.T) {
	for _, tc := range []struct {
		limits *limits
		token  string
		want   int
	}{
		{&limits{}, "member", 204},
		{&limits{refuse: "address"}, "expired", 429}, // guessing tokens
		{&limits{refuse: "address"}, "member", 204},  // an office behind a busy address
		{&limits{refuse: "user"}, "member", 429},
		{&limits{down: true}, "member", 204}, // an outage of Redis is not an outage of the product
	} {
		h, err := New(Config{Routes: []Route{{Pattern: "GET /me", Access: SignedIn, Handler: ok}}, MaxInFlight: 1, Metrics: prometheus.NewRegistry(),
			Sessions: people{}, Limits: tc.limits, SessionCookie: "session"})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("GET", "/me", nil)
		r.AddCookie(&http.Cookie{Name: "session", Value: tc.token})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want {
			t.Errorf("%+v, %s = %d, want %d", *tc.limits, tc.token, rec.Code, tc.want)
		}
	}
}

func TestOtherSitesCannotChangeAnything(t *testing.T) {
	h := newServer(t, 1, prometheus.NewRegistry(), Route{Pattern: "POST /x", Access: Public, Handler: ok})
	for site, want := range map[string]int{"cross-site": 403, "same-site": 403, "same-origin": 204} {
		r := httptest.NewRequest("POST", "/x", nil)
		r.Header.Set("Sec-Fetch-Site", site)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("%s = %d, want %d", site, rec.Code, want)
		}
	}
}

func TestResolveAddress(t *testing.T) {
	for _, tc := range []struct {
		remote, forwarded string
		hops              int
		want              string
	}{
		{"192.0.2.1:99", "", 0, "192.0.2.1"},
		{"192.0.2.1:99", "203.0.113.9", 0, "192.0.2.1"}, // no proxy: the header is the client's word
		{"10.0.0.1:99", "203.0.113.9", 1, "203.0.113.9"},
		{"10.0.0.1:99", "1.1.1.1, 203.0.113.9", 1, "203.0.113.9"}, // the first entry is invented
		{"10.0.0.1:99", "1.1.1.1, 203.0.113.9, 10.0.0.2", 2, "203.0.113.9"},
		{"10.0.0.1:99", "", 1, "10.0.0.1"},
		{"10.0.0.1:99", "garbage", 1, "unknown"},
		{"[2001:db8:1:2:3::4]:99", "", 0, "2001:db8:1:2::/64"},
		{"[::ffff:192.0.2.1]:99", "", 0, "192.0.2.1"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := resolveAddress(r, tc.hops); got != tc.want {
			t.Errorf("%+v = %s", tc, got)
		}
	}
}

func TestErrorsArePagesForPeopleAndJSONForPrograms(t *testing.T) {
	h := newServer(t, 1, prometheus.NewRegistry(),
		Route{Pattern: "GET /page", Access: Public, Handler: func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, 404, "not_found", "Gone <b>.") }},
		Route{Pattern: "GET /v1/thing", Access: Public, Handler: func(w http.ResponseWriter, r *http.Request) { WriteError(w, r, 404, "not_found", "Gone.") }})
	page := do(h, "GET", "/page", "")
	if !strings.Contains(page.Body.String(), "Gone &lt;b&gt;.") || !strings.Contains(page.Body.String(), "<!doctype html>") {
		t.Errorf("page = %s", page.Body)
	}
	if got := do(h, "GET", "/v1/thing", "").Body.String(); got != `{"error":{"code":"not_found","message":"Gone."}}` {
		t.Errorf("api = %s", got)
	}
}

func TestSlowRouteOutlivesTheServersDeadlines(t *testing.T) {
	h := newServer(t, 1, prometheus.NewRegistry(),
		Route{Pattern: "POST /slow", Access: Public, Timeout: 5 * time.Second, Handler: func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(400 * time.Millisecond):
				w.WriteHeader(http.StatusNoContent)
			case <-r.Context().Done():
				t.Error("cut short:", r.Context().Err())
			}
		}},
		Route{Pattern: "POST /broken", Access: Public, Handler: func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("half"))
			panic(http.ErrAbortHandler)
		}})
	server := httptest.NewUnstartedServer(h)
	server.Config.ReadTimeout, server.Config.WriteTimeout = 100*time.Millisecond, 100*time.Millisecond
	server.Start()
	defer server.Close()
	res, err := http.Post(server.URL+"/slow", "text/plain", strings.NewReader("x"))
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("slow = %v, %v", res, err)
	}
	_ = res.Body.Close()
	// A download that fails halfway must not look complete.
	res, err = http.Post(server.URL+"/broken", "text/plain", nil)
	if err == nil {
		_, err = io.ReadAll(res.Body)
		_ = res.Body.Close()
	}
	if err == nil {
		t.Error("half an answer looks whole")
	}
}
