package billing

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/stripe/stripe-go/v87"

	"github.com/chetto1983/basalgo/internal/config"
)

// seller is the part of Stripe that we use. The SDK fixes the API version.
type seller struct {
	stripe *stripe.Client
	// products maps plans to Stripe's products. A product survives changes of price, so
	// those who pay an old price keep their plan.
	products map[string]string
	// managed means that Stripe sells in its own name and pays the VAT.
	managed bool
}

func newSeller(cfg config.Stripe) seller {
	backend := &stripe.BackendConfig{
		HTTPClient:      &http.Client{Timeout: 10 * time.Second},
		EnableTelemetry: new(false),
		LeveledLogger:   &stripe.LeveledLogger{Level: stripe.LevelNull}, // errors are returned, and logged once
	}
	if cfg.APIURL != "" {
		backend.URL = stripe.String(cfg.APIURL)
	}
	return seller{
		stripe:   stripe.NewClient(cfg.SecretKey, stripe.WithBackends(stripe.NewBackendsWithConfig(backend))),
		products: cfg.Products,
		managed:  cfg.Managed,
	}
}

// newCustomer creates Stripe's record of a company. Asked twice, Stripe answers with the same.
func (s seller) newCustomer(ctx context.Context, tenantID string) (string, error) {
	params := &stripe.CustomerCreateParams{Metadata: map[string]string{"tenant_id": tenantID}}
	params.SetIdempotencyKey("customer-" + tenantID)
	c, err := s.stripe.V1Customers.Create(ctx, params)
	if err != nil {
		return "", err
	}
	return c.ID, nil
}

func (s seller) deleteCustomer(ctx context.Context, id string) error {
	_, err := s.stripe.V1Customers.Delete(ctx, id, nil)
	if missing(err) {
		return nil
	}
	return err
}

func missing(err error) bool {
	e, ok := errors.AsType[*stripe.Error](err)
	return ok && e.Code == stripe.ErrorCodeResourceMissing
}

// prices returns what each paid plan costs today, as text. The amount is the product's
// default price.
func (s seller) prices(ctx context.Context) (map[string]string, error) {
	products, err := s.onSale(ctx)
	if err != nil {
		return nil, err
	}
	prices := map[string]string{}
	for key, p := range products {
		prices[key] = priceText(p)
	}
	return prices, nil
}

func (s seller) onSale(ctx context.Context) (map[string]*stripe.Price, error) {
	params := &stripe.ProductListParams{}
	keys := map[string]string{}
	for key, id := range s.products {
		params.IDs = append(params.IDs, stripe.String(id))
		keys[id] = key
	}
	params.AddExpand("data.default_price")
	found := map[string]*stripe.Price{}
	for p, err := range s.stripe.V1Products.List(ctx, params).All(ctx) {
		if err != nil {
			return nil, err
		}
		if key := keys[p.ID]; key != "" && p.DefaultPrice != nil {
			found[key] = p.DefaultPrice
		}
	}
	return found, nil
}

// checkout returns the address of the page where the company pays for plan.
func (s seller) checkout(ctx context.Context, customerID string, plan Plan, trial bool, back string) (string, error) {
	onSale, err := s.onSale(ctx)
	if err != nil {
		return "", err
	}
	price := onSale[plan.Key]
	if price == nil {
		return "", fmt.Errorf("the product of the plan %q has no default price in Stripe", plan.Key)
	}
	params := &stripe.CheckoutSessionCreateParams{
		Mode:       stripe.String(string(stripe.CheckoutSessionModeSubscription)),
		Customer:   stripe.String(customerID),
		LineItems:  []*stripe.CheckoutSessionCreateLineItemParams{{Price: stripe.String(price.ID), Quantity: stripe.Int64(1)}},
		SuccessURL: stripe.String(back + "?paid=1"),
		CancelURL:  stripe.String(back),
	}
	if trial {
		params.SubscriptionData = &stripe.CheckoutSessionCreateSubscriptionDataParams{TrialPeriodDays: new(plan.TrialDays)}
	}
	if s.managed {
		params.ManagedPayments = &stripe.CheckoutSessionCreateManagedPaymentsParams{Enabled: new(true)}
	} else {
		// Stripe computes the VAT, and we owe it. It needs the address, and a company's number.
		params.AutomaticTax = &stripe.CheckoutSessionCreateAutomaticTaxParams{Enabled: new(true)}
		params.TaxIDCollection = &stripe.CheckoutSessionCreateTaxIDCollectionParams{Enabled: new(true)}
		params.BillingAddressCollection = stripe.String("required")
		params.CustomerUpdate = &stripe.CheckoutSessionCreateCustomerUpdateParams{Address: stripe.String("auto"), Name: stripe.String("auto")}
	}
	session, err := s.stripe.V1CheckoutSessions.Create(ctx, params)
	if err != nil {
		return "", err
	}
	return session.URL, nil
}

// portal returns the address of the page where the company changes card or plan, cancels and
// finds its invoices.
func (s seller) portal(ctx context.Context, customerID, back string) (string, error) {
	session, err := s.stripe.V1BillingPortalSessions.Create(ctx, &stripe.BillingPortalSessionCreateParams{
		Customer: stripe.String(customerID), ReturnURL: stripe.String(back),
	})
	if err != nil {
		return "", err
	}
	return session.URL, nil
}

// subscription is what a company pays for now. The zero value is nothing.
type subscription struct {
	plan, status      string
	periodEnd, endsAt *time.Time
	// more counts the other subscriptions that are paid at the same time.
	more int
}

// current reads the customer's subscription from Stripe. A payment that failed keeps the
// plan while Stripe tries again: Stripe's settings say for how long.
func (s seller) current(ctx context.Context, customerID string) (subscription, error) {
	var best *stripe.Subscription
	paid := 0
	for candidate, err := range s.stripe.V1Subscriptions.List(ctx, &stripe.SubscriptionListParams{Customer: stripe.String(customerID)}).All(ctx) {
		if missing(err) {
			return subscription{}, nil // the customer was deleted, with all it had
		}
		if err != nil {
			return subscription{}, err
		}
		switch candidate.Status {
		case stripe.SubscriptionStatusTrialing, stripe.SubscriptionStatusActive, stripe.SubscriptionStatusPastDue:
			paid++
			if best == nil || candidate.Created > best.Created {
				best = candidate
			}
		}
	}
	if best == nil {
		return subscription{}, nil
	}
	if best.Items == nil || len(best.Items.Data) == 0 || best.Items.Data[0].Price == nil || best.Items.Data[0].Price.Product == nil {
		return subscription{}, fmt.Errorf("subscription %s has no product", best.ID)
	}
	item := best.Items.Data[0]
	found := subscription{status: string(best.Status), periodEnd: moment(item.CurrentPeriodEnd), endsAt: moment(best.CancelAt), more: paid - 1}
	if best.CancelAtPeriodEnd {
		found.endsAt = found.periodEnd
	}
	for key, id := range s.products {
		if id == item.Price.Product.ID {
			found.plan = key
			return found, nil
		}
	}
	// Someone pays and would get nothing, so this must not pass in silence.
	return subscription{}, fmt.Errorf("subscription %s is for product %s, which is no plan of ours", best.ID, item.Price.Product.ID)
}

func moment(unix int64) *time.Time {
	if unix == 0 {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

// wholeUnits are the currencies whose amounts Stripe does not divide by 100:
// https://docs.stripe.com/currencies#zero-decimal
const wholeUnits = " bif clp djf gnf jpy kmf krw mga pyg rwf vnd vuv xaf xof xpf "

func priceText(p *stripe.Price) string {
	currency := string(p.Currency)
	amount := fmt.Sprintf("%d.%02d", p.UnitAmount/100, p.UnitAmount%100)
	if strings.Contains(wholeUnits, " "+currency+" ") {
		amount = fmt.Sprint(p.UnitAmount)
	}
	text := amount + " " + strings.ToUpper(currency)
	if p.Recurring == nil {
		return text
	}
	if p.Recurring.IntervalCount > 1 {
		return fmt.Sprintf("%s every %d %ss", text, p.Recurring.IntervalCount, p.Recurring.Interval)
	}
	return text + " per " + string(p.Recurring.Interval)
}
