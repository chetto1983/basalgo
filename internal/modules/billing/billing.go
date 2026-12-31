// Package billing sells plans through Stripe. The plan of each company is a row of ours,
// copied from Stripe whenever something changes there, so the product works while Stripe
// does not. No card number passes through here: Stripe's own pages ask for it.
package billing

import (
	"context"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"maps"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/web"
)

// Plan is what a company can buy, and what it gets. Name and price come from Stripe, where
// they can change without a release.
type Plan struct {
	Key  string
	Name string
	// Seats is how many people the company may have. 0 means no limit.
	Seats     int
	TrialDays int64
}

// Plans is the offer: change it for your product. The first plan is free, and is what a
// company has when it pays nothing. Each of the others needs a product in Stripe.
var Plans = []Plan{
	{Key: "free", Name: "Free", Seats: 3},
	{Key: "pro", Name: "Pro", Seats: 50, TrialDays: 14},
}

// planOf returns the plan called key, or the free one if it is no longer on offer.
func planOf(key string) Plan {
	for _, p := range Plans {
		if p.Key == key {
			return p
		}
	}
	return Plans[0]
}

// Seats returns how many people the company that tx acts for may have, or 0 for no limit.
func Seats(ctx context.Context, tx pgx.Tx) (int, error) {
	key := Plans[0].Key
	err := tx.QueryRow(ctx, `SELECT plan FROM billing.companies`).Scan(&key)
	if err != nil && !db.IsNoRows(err) {
		return 0, err
	}
	return planOf(key).Seats, nil
}

//go:embed migrations pages
var files embed.FS

func sub(dir string) fs.FS {
	d, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return d
}

// Module returns the feature. Without a Stripe key it has a table and nothing else, so that
// turning it on later needs no migration.
func Module(cfg config.Stripe) (module.Module, error) {
	m := module.Module{Name: "billing", Migrations: sub("migrations")}
	if cfg.SecretKey == "" {
		return m, nil
	}
	left := maps.Clone(cfg.Products)
	for _, p := range Plans[1:] {
		if left[p.Key] == "" {
			return m, fmt.Errorf("BASALGO_STRIPE_PRODUCTS has no product for the plan %q", p.Key)
		}
		delete(left, p.Key)
	}
	for key := range left {
		return m, fmt.Errorf("BASALGO_STRIPE_PRODUCTS names %q, which is not a plan", key)
	}
	seller := newSeller(cfg)
	m.Routes = func(d module.Deps) []httpapi.Route { return routes(d, seller, cfg.WebhookSecret) }
	m.Forget = func(ctx context.Context, pool *pgxpool.Pool, tenantID string) error {
		return books{pool, seller}.forget(ctx, tenantID)
	}
	m.Jobs = func(workers *river.Workers, pool *pgxpool.Pool) {
		river.AddWorker(workers, &syncer{books: books{pool, seller}})
		river.AddWorker(workers, &checker{pool: pool})
	}
	m.Periodic = []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(6*time.Hour),
		func() (river.JobArgs, *river.InsertOpts) { return checkArgs{}, nil }, &river.PeriodicJobOpts{RunOnStart: true})}
	return m, nil
}

type handler struct {
	module.Deps
	books
	webhookSecret string
	page, leaving *template.Template
}

func routes(d module.Deps, seller seller, webhookSecret string) []httpapi.Route {
	h := handler{
		Deps: d, books: books{d.Pool, seller}, webhookSecret: webhookSecret,
		page: web.Page(sub("pages"), "billing.html"), leaving: web.Page(sub("pages"), "leaving.html"),
	}
	return []httpapi.Route{
		{Pattern: "GET /c/{company}/billing", Access: httpapi.Owner, Handler: h.show},
		{Pattern: "POST /c/{company}/billing/checkout", Access: httpapi.Owner, Handler: h.checkout},
		{Pattern: "POST /c/{company}/billing/portal", Access: httpapi.Owner, Handler: h.portal},
		{Pattern: "POST /webhooks/stripe", Access: httpapi.Public, Handler: h.webhook},
	}
}
