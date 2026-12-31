//go:build integration

package billing

import (
	"context"
	"testing"

	"github.com/stripe/stripe-go/v87"

	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/testenv"
)

// The other tests talk to a stand-in of ours, which believes whatever we send. This one is
// Stripe's, and refuses parameters that are not in its published API. It answers with fixed
// examples, so only the requests are tested.
func TestStripeKnowsOurRequests(t *testing.T) {
	ctx := context.Background()
	cfg := config.Stripe{SecretKey: "sk_test_x", APIURL: testenv.Require(t, "BASALGO_TEST_STRIPE_URL")}
	for p, err := range newSeller(cfg).stripe.V1Products.List(ctx, nil).All(ctx) {
		if err != nil {
			t.Fatal(err)
		}
		cfg.Products = map[string]string{"pro": p.ID}
		break
	}
	for _, cfg.Managed = range []bool{false, true} {
		s := newSeller(cfg)
		if id, err := s.newCustomer(ctx, "a"); err != nil || id == "" {
			t.Errorf("customer = %q, %v", id, err)
		}
		if prices, err := s.prices(ctx); err != nil || prices["pro"] == "" {
			t.Errorf("prices = %v, %v", prices, err)
		}
		if to, err := s.checkout(ctx, "cus_1", Plans[1], true, "https://example.com"); err != nil || to == "" {
			t.Errorf("checkout, managed=%t = %q, %v", cfg.Managed, to, err)
		}
		if to, err := s.portal(ctx, "cus_1", "https://example.com"); err != nil || to == "" {
			t.Errorf("portal = %q, %v", to, err)
		}
	}
	if err := newSeller(cfg).deleteCustomer(ctx, "cus_1"); err != nil {
		t.Errorf("delete customer: %v", err)
	}
	for _, err := range newSeller(cfg).stripe.V1Subscriptions.List(ctx, &stripe.SubscriptionListParams{Customer: stripe.String("cus_1")}).All(ctx) {
		if err != nil {
			t.Errorf("subscriptions: %v", err)
		}
		break
	}
}
