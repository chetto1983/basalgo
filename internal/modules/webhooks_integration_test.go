//go:build integration

package modules_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
)

// receiver is a customer's program.
type receiver struct {
	*httptest.Server
	mu     sync.Mutex
	status int
	got    []string // the types
	ids    map[string]int
}

func newReceiver(t *testing.T) *receiver {
	r := &receiver{status: 204, ids: map[string]int{}}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		defer r.mu.Unlock()
		kind := regexp.MustCompile(`"type":"([^"]+)"`).FindStringSubmatch(string(body))
		if len(kind) == 2 && strings.HasPrefix(req.Header.Get("webhook-signature"), "v1,") {
			r.got = append(r.got, kind[1])
			r.ids[req.Header.Get("webhook-id")]++
		}
		if r.status == 302 {
			w.Header().Set("Location", "/elsewhere")
		}
		w.WriteHeader(r.status)
	}))
	t.Cleanup(r.Close)
	return r
}

func (r *receiver) answer(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.status, r.got = status, nil
}

func (r *receiver) types() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.got, " ")
}

func (p product) work(all []module.Module) {
	p.t.Helper()
	workers := river.NewWorkers()
	mail.AddWorker(workers, must(mail.New("smtp://localhost:1", "x@example.com")))
	for _, m := range all {
		if m.Jobs != nil {
			m.Jobs(workers, p.app)
		}
	}
	client, err := jobs.NewWorker(p.app, workers, nil, 4, time.Second, prometheus.NewRegistry())
	if err != nil {
		p.t.Fatal(err)
	}
	if err := client.Start(context.Background()); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { _ = client.Stop(context.Background()) })
}

func (p product) until(want, sql string) {
	p.t.Helper()
	got := ""
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if got = p.text(sql); got == want {
			return
		}
	}
	p.t.Fatalf("%s = %q, want %q", sql, got, want)
}

const lastState = `SELECT coalesce((SELECT state || ' ' || attempts || ' ' || result FROM webhooks.deliveries ORDER BY created_at DESC LIMIT 1), '')`

func TestCustomersHearEvents(t *testing.T) {
	all := must(modules.Enabled(config.Config{DemoEnabled: true, WebhooksAllowPrivate: true}))
	p := start(t, all)
	p.work(all)
	anna := apitest.SignIn(t, p.api, p.app, "anna@example.com")
	anna.CreateCompany(t, "Acme")
	anna.CreateCompany(t, "Rival")
	mine, other := newReceiver(t), newReceiver(t)
	page := anna.Post("/c/acme/webhooks", "url", mine.URL+"/hook").Body.String()
	anna.Post("/c/rival/webhooks", "url", other.URL)
	secret := regexp.MustCompile(`whsec_[A-Za-z0-9&#;+/]+=*`).FindString(page)
	if secret == "" || strings.Contains(anna.Get("/c/acme/webhooks").Body.String(), "whsec_") {
		t.Error("the secret must be shown once")
	}

	bruno := apitest.SignIn(t, p.api, p.app, "bruno@example.com")
	anna.Post("/c/acme/invitations", "email", "bruno@example.com", "role", "member")
	bruno.Post("/invitations/" + p.text(`SELECT id::text FROM accounts.invitations`) + "/accept")
	p.until("delivered 1 answered 204", lastState)
	bruno.Post("/c/acme/leave")
	p.until("2", `SELECT count(*)::text FROM webhooks.deliveries WHERE state = 'delivered'`)
	p.call(newKey(t, anna, "acme", "member"), "POST", "/v1/companies/acme/pings", `{"message":"x"}`, "")
	p.until("3", `SELECT count(*)::text FROM webhooks.deliveries WHERE state = 'delivered'`)
	if got := mine.types(); got != "member.join member.leave ping.processed" {
		t.Errorf("acme heard %q", got)
	}
	if got := other.types(); got != "" {
		t.Errorf("rival heard %q", got)
	}

	// An address that fails is tried again, with the same ID. A redirect is a failure too.
	test := "/c/acme/webhooks/" + p.text(`SELECT id::text FROM webhooks.endpoints WHERE url LIKE '%/hook'`)
	mine.answer(302)
	anna.Post(test + "/test")
	p.until("waiting 1 answered 302", lastState)
	mine.answer(200)
	p.until("delivered 2 answered 200", lastState) // the first wait is 5 seconds
	id := p.text(`SELECT id::text FROM webhooks.deliveries ORDER BY created_at DESC LIMIT 1`)
	if mine.ids[id] != 2 {
		t.Errorf("ids = %v, want %s twice", mine.ids, id)
	}
	anna.Post("/c/acme/webhooks/deliveries/" + id + "/repeat")
	p.until("delivered 1 answered 200", lastState)

	// After the last attempt the address is turned off, and says so.
	mine.answer(500)
	anna.Post(test + "/test")
	p.until("waiting 1 answered 500", lastState)
	if _, err := p.owner.Exec(context.Background(), `UPDATE webhooks.deliveries SET attempts = 7 WHERE state = 'waiting'`); err != nil {
		t.Fatal(err)
	}
	p.until("failed 8 answered 500", lastState)
	if page := anna.Get("/c/acme/webhooks").Body.String(); !strings.Contains(page, "off since") {
		t.Errorf("the page does not say that the address is off: %s", page)
	}
	if page := anna.Get("/c/acme/activity").Body.String(); !strings.Contains(page, "turned off the webhook") {
		t.Error("the activity does not say it")
	}
	anna.Post(test + "/test")
	if n := p.text(`SELECT count(*)::text FROM webhooks.deliveries WHERE state = 'waiting'`); n != "0" {
		t.Errorf("%s messages for an address that is off", n)
	}
	mine.answer(200)
	anna.Post(test + "/enable")
	anna.Post(test + "/test")
	p.until("delivered 1 answered 200", lastState)
}

func TestWebhooksStayOutOfOurNetwork(t *testing.T) {
	p := start(t, enabled)
	p.work(enabled)
	anna := apitest.SignIn(t, p.api, p.app, "anna@example.com")
	anna.CreateCompany(t, "Acme")
	for _, address := range []string{"http://example.com", "https://127.0.0.1", "https://[::1]:8080", "https://169.254.169.254/latest", "https://10.0.0.1", "https://a:b@example.com", "ftp://example.com", "x", ""} {
		if code := anna.Post("/c/acme/webhooks", "url", address).Code; code != 422 {
			t.Errorf("%q = %d", address, code)
		}
	}
	// A name can point inside. Only the worker finds out.
	mine := newReceiver(t)
	_, port, _ := strings.Cut(strings.TrimPrefix(mine.URL, "http://"), ":")
	if code := anna.Post("/c/acme/webhooks", "url", "https://localhost:"+port).Code; code != 200 {
		t.Fatalf("add = %d", code)
	}
	anna.Post("/c/acme/webhooks/" + p.text(`SELECT id::text FROM webhooks.endpoints`) + "/test")
	p.until("waiting 1 the address is not public", lastState)
	for range 5 {
		anna.Post("/c/acme/webhooks", "url", "https://example.com")
	}
	if n := p.text(`SELECT count(*)::text FROM webhooks.endpoints`); n != "5" {
		t.Errorf("%s addresses, want at most 5", n)
	}
}
