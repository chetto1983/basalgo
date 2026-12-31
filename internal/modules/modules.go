// Package modules is the list of features in this build. Adding a feature is one directory
// here and one line below.
package modules

import (
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/accounts"
	"github.com/chetto1983/basalgo/internal/modules/pings"
)

// Enabled returns the modules in migration order: one that references another's tables comes
// after it. Every process must get the same configuration.
func Enabled(cfg config.Config) []module.Module {
	enabled := []module.Module{accounts.Module(cfg.OIDC)}
	if cfg.DemoEnabled {
		enabled = append(enabled, pings.Module())
	}
	return enabled
}

// Sessions is how the HTTP layer learns who is asking.
func Sessions(pool *pgxpool.Pool) httpapi.Authenticator { return accounts.Sessions{Pool: pool} }

// SessionCookie is the cookie Sessions reads its token from.
func SessionCookie(publicURL string) string { return accounts.SessionCookie(publicURL) }
