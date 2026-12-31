// Package modules is the list of features in this build. Adding a feature is one directory
// here and one line below.
package modules

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/apidoc"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/idempotency"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/accounts"
	"github.com/chetto1983/basalgo/internal/modules/billing"
	"github.com/chetto1983/basalgo/internal/modules/pings"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

// Enabled returns the modules in migration order: one that references another's tables comes
// after it. Every process must get the same configuration.
func Enabled(cfg config.Config) ([]module.Module, error) {
	sales, err := billing.Module(cfg.Stripe)
	if err != nil {
		return nil, err
	}
	var seats accounts.SeatLimit
	if sales.Routes != nil {
		seats = billing.Seats
	}
	features := []module.Module{sales}
	if cfg.DemoEnabled {
		features = append(features, pings.Module())
	}
	o := accounts.Options{Providers: cfg.OIDC, Seats: seats}
	for _, m := range features {
		if m.Forget != nil {
			o.Outside = append(o.Outside, m.Forget)
		}
	}
	enabled := append([]module.Module{idempotency.Module(), webhooks.Module(cfg.WebhooksAllowPrivate), accounts.Module(o)}, features...)
	return append(enabled, apidoc.Module(enabled)), nil
}

// Sessions is how the HTTP layer learns who is asking.
func Sessions(pool *pgxpool.Pool, operators []string) httpapi.Authenticator {
	return accounts.Sessions{Pool: pool, Operators: operators}
}

// SessionCookie is the cookie Sessions reads its token from.
func SessionCookie(publicURL string) string { return accounts.SessionCookie(publicURL) }
