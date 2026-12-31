package billing

import (
	"testing"

	"github.com/stripe/stripe-go/v87"

	"github.com/chetto1983/basalgo/internal/config"
)

func TestPriceText(t *testing.T) {
	month := &stripe.PriceRecurring{Interval: "month", IntervalCount: 1}
	for want, p := range map[string]*stripe.Price{
		"29.00 EUR per month":      {UnitAmount: 2900, Currency: "eur", Recurring: month},
		"0.05 EUR per month":       {UnitAmount: 5, Currency: "eur", Recurring: month},
		"2900 JPY per month":       {UnitAmount: 2900, Currency: "jpy", Recurring: month},
		"99.50 USD every 3 months": {UnitAmount: 9950, Currency: "usd", Recurring: &stripe.PriceRecurring{Interval: "month", IntervalCount: 3}},
		"10.00 EUR":                {UnitAmount: 1000, Currency: "eur"},
	} {
		if got := priceText(p); got != want {
			t.Errorf("price = %q, want %q", got, want)
		}
	}
}

func TestEveryPaidPlanNeedsAProduct(t *testing.T) {
	for name, products := range map[string]map[string]string{
		"none":    {},
		"unknown": {"pro": "prod_1", "gold": "prod_2"},
	} {
		if _, err := Module(config.Stripe{SecretKey: "x", Products: products}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	m, err := Module(config.Stripe{})
	if err != nil || m.Routes != nil || m.Jobs != nil || m.Migrations == nil {
		t.Errorf("without a key = %+v, %v: want the table alone", m, err)
	}
}
