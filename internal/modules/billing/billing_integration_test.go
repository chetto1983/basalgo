//go:build integration

package billing_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/billing"
	"github.com/chetto1983/basalgo/internal/stripetest"
)

var tenants = map[string]string{"a": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "b": "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"}

// owners signs everyone in as the owner of the company they name.
type owners struct{}

func (owners) AuthenticateKey(context.Context, string, string) (*auth.Principal, error) {
	return nil, nil
}

func (owners) Authenticate(_ context.Context, _, slug string) (*auth.Principal, error) {
	return &auth.Principal{UserID: "11111111-1111-1111-1111-111111111111", Email: "anna@example.com",
		Tenant: &auth.Tenant{ID: tenants[slug], Slug: slug, Name: slug, Role: auth.Owner}}, nil
}

type stack struct {
	*apitest.Browser
	t      *testing.T
	stripe *stripetest.Account
	module module.Module
	app    *pgxpool.Pool
	owner  *pgxpool.Pool
}

func newStack(t *testing.T) stack {
	t.Helper()
	s := stack{t: t, stripe: stripetest.New(t)}
	var err error
	if s.module, err = billing.Module(s.stripe.Config); err != nil {
		t.Fatal(err)
	}
	d := dbtest.Migrated(t, module.Schemas([]module.Module{s.module})...)
	s.app, s.owner = dbtest.Open(t, d.App), dbtest.Open(t, d.Migrate)
	s.Browser = apitest.NewBrowser(apitest.New(t, s.app, owners{}, apitest.Unlimited{}, s.module))
	s.Cookies["session"] = "any"
	return s
}

func (s stack) text(sql string) (v string) {
	s.t.Helper()
	if err := s.owner.QueryRow(context.Background(), sql).Scan(&v); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (s stack) plans() string {
	return s.text(`SELECT coalesce(string_agg(left(tenant_id::text, 1) || '=' || plan || ':' || status, ' ' ORDER BY tenant_id), '') FROM billing.companies`)
}

func (s stack) history() string {
	return s.text(`SELECT coalesce(string_agg(left(tenant_id::text, 1) || ': ' || actor || ' ' || summary, '; ' ORDER BY id), '') FROM audit.events`)
}

// notify delivers a webhook.
func (s stack) notify(customer string) {
	s.t.Helper()
	body, signature := stripetest.Event("customer.subscription.updated", customer, stripetest.Config.WebhookSecret, time.Now())
	if code := s.deliver(body, signature); code != http.StatusNoContent {
		s.t.Fatalf("webhook = %d", code)
	}
}

func (s stack) deliver(body []byte, signature string) int {
	r := httptest.NewRequest(http.MethodPost, "/webhooks/stripe", strings.NewReader(string(body)))
	r.Header.Set("Stripe-Signature", signature)
	return s.Do(r).Code
}

// work runs the worker until no job is left.
func (s stack) work(periodic ...*river.PeriodicJob) {
	s.t.Helper()
	workers := river.NewWorkers()
	s.module.Jobs(workers, s.app)
	client, err := jobs.NewWorker(s.app, workers, periodic, 4, time.Second, prometheus.NewRegistry())
	if err != nil {
		s.t.Fatal(err)
	}
	if err := client.Start(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = client.Stop(context.Background()) }()
	left := `SELECT count(*)::text FROM river.river_job WHERE state <> 'completed'`
	for deadline := time.Now().Add(15 * time.Second); s.text(left) != "0" || periodic != nil && s.text(`SELECT count(*)::text FROM river.river_job`) == "0"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			s.t.Fatalf("jobs left: %s", s.text(`SELECT string_agg(kind || ' ' || state || ' ' || coalesce(errors::text, ''), '; ') FROM river.river_job`))
		}
	}
}

var later = time.Now().Add(20 * 24 * time.Hour)

func TestCompanySubscribes(t *testing.T) {
	s := newStack(t)
	page := s.Get("/c/a/billing").Body.String()
	for _, want := range []string{"29.00 EUR per month", "Try 14 days free", "Up to 3 people", "current"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page does not say %q: %s", want, page)
		}
	}
	for range 2 { // the first time the person comes back without paying
		rec := s.Post("/c/a/billing/checkout", "plan", "pro")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `url=https://checkout.stripe.com/c/pay/cs_test"`) {
			t.Fatalf("checkout = %d %s", rec.Code, rec.Body)
		}
	}
	if n := s.stripe.Customers(); n != 1 {
		t.Errorf("%d customers for one company", n)
	}
	asked := s.stripe.Checkout()
	for field, want := range map[string]string{
		"mode": "subscription", "customer": "cus_1", "line_items[0][price]": "price_test",
		"subscription_data[trial_period_days]": "14", "automatic_tax[enabled]": "true", "managed_payments[enabled]": "",
		"success_url": apitest.PublicURL + "/c/a/billing?paid=1",
	} {
		if got := asked.Get(field); got != want {
			t.Errorf("checkout %s = %q, want %q", field, got, want)
		}
	}

	// Back from Stripe before the webhook.
	s.stripe.Subscribe("cus_1", stripetest.Subscription(stripetest.Product, "trialing", later))
	if page := s.Get("/c/a/billing?paid=1").Body.String(); !strings.Contains(page, "The trial ends on "+later.UTC().Format("2 January 2006")) {
		t.Errorf("after paying: %s", page)
	}
	s.notify("cus_1")
	s.notify("cus_1")
	s.work()
	if got := s.plans(); got != "a=pro:trialing" {
		t.Errorf("plans = %s", got)
	}
	if got := s.history(); got != "a: anna@example.com changed the plan from Free to Pro" {
		t.Errorf("one change was recorded as %q", got)
	}
	// Someone with a subscription cannot buy a second one.
	if rec := s.Post("/c/a/billing/checkout", "plan", "pro"); !strings.Contains(rec.Body.String(), "https://billing.stripe.com/") {
		t.Errorf("second checkout = %d %s", rec.Code, rec.Body)
	}

	// The trial is for once.
	s.stripe.Subscribe("cus_1")
	s.notify("cus_1")
	s.work()
	if page := s.Get("/c/a/billing").Body.String(); !strings.Contains(page, "Choose Pro") || strings.Contains(page, "days free") {
		t.Errorf("after the trial: %s", page)
	}
	if s.Post("/c/a/billing/checkout", "plan", "pro"); s.stripe.Checkout().Has("subscription_data[trial_period_days]") {
		t.Error("a second trial was offered to Stripe")
	}
}

func TestFailedPaymentLimitsTheRightCompany(t *testing.T) {
	s := newStack(t)
	for i, slug := range []string{"a", "b"} {
		s.Post("/c/"+slug+"/billing/checkout", "plan", "pro")
		s.stripe.Subscribe([]string{"cus_1", "cus_2"}[i], stripetest.Subscription(stripetest.Product, "active", later))
		s.Get("/c/" + slug + "/billing?paid=1")
	}
	// Stripe still tries to take the money, so the company keeps its plan and is told.
	s.stripe.Subscribe("cus_2", stripetest.Subscription(stripetest.Product, "past_due", later))
	s.notify("cus_2")
	s.work()
	if got := s.plans(); got != "a=pro:active b=pro:past_due" {
		t.Errorf("after a failed payment: %s", got)
	}
	if !strings.Contains(s.Get("/c/b/billing").Body.String(), "last payment failed") || strings.Contains(s.Get("/c/a/billing").Body.String(), "last payment failed") {
		t.Error("the wrong company is told")
	}
	// Then it gives up.
	s.stripe.Subscribe("cus_2", stripetest.Subscription(stripetest.Product, "unpaid", later))
	s.notify("cus_2")
	s.notify("cus_someone_else")
	s.work()
	if got := s.plans(); got != "a=pro:active b=free:" {
		t.Errorf("after Stripe gave up: %s", got)
	}
	if got := s.history(); !strings.HasSuffix(got, "b: The system changed the plan from Pro to Free") {
		t.Errorf("history = %s", got)
	}
}

func TestLostWebhookIsMadeUpFor(t *testing.T) {
	s := newStack(t)
	s.Post("/c/a/billing/checkout", "plan", "pro")
	s.stripe.Subscribe("cus_1", stripetest.Subscription(stripetest.Product, "active", time.Now().Add(-48*time.Hour)))
	s.Get("/c/a/billing?paid=1")
	s.stripe.Subscribe("cus_1") // cancelled, and nobody said so
	s.work(s.module.Periodic...)
	if got := s.plans(); got != "a=free:" {
		t.Errorf("plans = %s", got)
	}
}

func TestForgedWebhooksAreRefused(t *testing.T) {
	s := newStack(t)
	secret := stripetest.Config.WebhookSecret
	body, good := stripetest.Event("customer.subscription.updated", "cus_1", secret, time.Now())
	_, forged := stripetest.Event("customer.subscription.updated", "cus_1", "whsec_guess", time.Now())
	_, old := stripetest.Event("customer.subscription.updated", "cus_1", secret, time.Now().Add(-time.Hour))
	changed := []byte(strings.Replace(string(body), "cus_1", "cus_2", 1))
	for why, code := range map[string]int{
		"no signature":     s.deliver(body, ""),
		"another secret":   s.deliver(body, forged),
		"an old signature": s.deliver(body, old),
		"a changed body":   s.deliver(changed, good),
		"no body":          s.deliver(nil, good),
	} {
		if code != http.StatusBadRequest {
			t.Errorf("%s = %d", why, code)
		}
	}
	if n := s.text(`SELECT count(*)::text FROM river.river_job`); n != "0" {
		t.Errorf("forged webhooks left %s jobs", n)
	}
	if code := s.deliver(body, good); code != http.StatusNoContent {
		t.Errorf("the right webhook = %d, so the checks above prove nothing", code)
	}
}

func TestUnknownProductIsAnError(t *testing.T) {
	s := newStack(t)
	s.Post("/c/a/billing/checkout", "plan", "pro")
	s.stripe.Subscribe("cus_1", stripetest.Subscription("prod_other", "active", later))
	s.Get("/c/a/billing?paid=1")
	if got := s.plans(); got != "a=free:" {
		t.Errorf("plans = %s", got)
	}
}

func TestStripeIsDown(t *testing.T) {
	s := newStack(t)
	s.stripe.Close()
	if rec := s.Get("/c/a/billing"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "does not answer") {
		t.Errorf("page = %d %s", rec.Code, rec.Body)
	}
	if rec := s.Post("/c/a/billing/checkout", "plan", "pro"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("checkout = %d", rec.Code)
	}
}
