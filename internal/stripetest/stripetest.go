// Package stripetest is a Stripe account for tests. It knows one product, remembers what it
// was asked, and says what the test tells it to.
package stripetest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/chetto1983/basalgo/internal/config"
)

// Product is the product behind the plan "pro".
const Product = "prod_test"

// Config points nowhere. New returns one that points to a server.
var Config = config.Stripe{
	SecretKey: "sk_test_x", WebhookSecret: "whsec_test", Products: map[string]string{"pro": Product}, APIURL: "http://127.0.0.1:1",
}

// Account is the server. Its fields are safe to touch between requests.
type Account struct {
	*httptest.Server
	Config config.Stripe

	mu            sync.Mutex
	customers     int
	deleted       []string
	subscriptions map[string][]map[string]any
	checkout      url.Values
}

// New starts an account that ends with the test.
func New(t *testing.T) *Account {
	t.Helper()
	a := &Account{Config: Config, subscriptions: map[string][]map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/products", func(w http.ResponseWriter, _ *http.Request) {
		list(w, map[string]any{"id": Product, "default_price": map[string]any{
			"id": "price_test", "unit_amount": 2900, "currency": "eur", "recurring": map[string]any{"interval": "month", "interval_count": 1},
		}})
	})
	mux.HandleFunc("POST /v1/customers", func(w http.ResponseWriter, _ *http.Request) {
		a.customers++
		answer(w, map[string]any{"id": fmt.Sprintf("cus_%d", a.customers)})
	})
	mux.HandleFunc("DELETE /v1/customers/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if slices.Contains(a.deleted, id) {
			w.WriteHeader(http.StatusNotFound)
			answer(w, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "resource_missing"}})
			return
		}
		a.deleted = append(a.deleted, id)
		answer(w, map[string]any{"id": id, "deleted": true})
	})
	mux.HandleFunc("POST /v1/checkout/sessions", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		a.checkout = r.PostForm
		answer(w, map[string]any{"id": "cs_test", "url": "https://checkout.stripe.com/c/pay/cs_test"})
	})
	mux.HandleFunc("POST /v1/billing_portal/sessions", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"id": "bps_test", "url": "https://billing.stripe.com/p/session/test"})
	})
	mux.HandleFunc("GET /v1/subscriptions", func(w http.ResponseWriter, r *http.Request) {
		list(w, a.subscriptions[r.FormValue("customer")]...)
	})
	a.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	a.Config.APIURL = a.URL
	t.Cleanup(a.Close)
	return a
}

// Customers counts the customers created.
func (a *Account) Customers() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.customers
}

// Deleted lists the customers that were deleted.
func (a *Account) Deleted() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.deleted)
}

// Checkout returns what the last checkout was created with.
func (a *Account) Checkout() url.Values {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.checkout
}

// Subscribe makes these the customer's subscriptions.
func (a *Account) Subscribe(customer string, subscriptions ...map[string]any) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.subscriptions[customer] = subscriptions
}

// Subscription is one for product, paid until end.
func Subscription(product, status string, end time.Time) map[string]any {
	return map[string]any{"id": "sub_" + status, "status": status, "created": end.Unix(), "items": map[string]any{
		"object": "list", "data": []any{map[string]any{
			"id": "si_test", "current_period_end": end.Unix(), "price": map[string]any{"id": "price_old", "product": product},
		}},
	}}
}

// Event returns the body and the signature header of a webhook about customer.
func Event(kind, customer, secret string, at time.Time) (body []byte, signature string) {
	body, _ = json.MarshalIndent(map[string]any{
		"id": "evt_test", "object": "event", "type": kind, "api_version": "2020-08-27",
		"data": map[string]any{"object": map[string]any{"id": "sub_test", "customer": customer, "status": "active"}},
	}, "", "  ")
	signed := stripe.GenerateTestSignedPayload(&stripe.UnsignedPayload{Payload: body, Secret: secret, Timestamp: at})
	return body, signed.Header
}

func list(w http.ResponseWriter, items ...map[string]any) {
	if items == nil {
		items = []map[string]any{}
	}
	answer(w, map[string]any{"object": "list", "data": items, "has_more": false})
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
