// Package db owns the Postgres connection, the schema and the roles.
package db

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/redact"
	"github.com/chetto1983/basalgo/internal/wait"
)

const (
	// AppRole is the unprivileged role the API and the worker connect as.
	AppRole = "basalgo_app"
	// MigrateRole owns the tables. Only `basalgo migrate` uses it.
	MigrateRole = "basalgo_migrate"
)

// Open connects and pings. Errors never carry the password.
func Open(ctx context.Context, url string, maxConns int) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, errors.New("database url: " + redact.Error(err))
	}
	cfg.MaxConns = int32(maxConns)
	cfg.MaxConnIdleTime = 5 * time.Minute
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, errors.New("database pool: " + redact.Error(err))
	}
	if err := wait.Until(ctx, starting, pool.Ping); err != nil {
		pool.Close()
		return nil, errors.New("database ping: " + redact.Error(err))
	}
	return pool, nil
}

// starting tells a server that is not up yet from one that refuses us.
func starting(err error) bool {
	if refusal, ok := errors.AsType[*pgconn.PgError](err); ok {
		return refusal.Code == "57P03" // cannot_connect_now
	}
	_, unreachable := errors.AsType[*pgconn.ConnectError](err)
	return unreachable
}

// ErrRLSBypass reports a role that ignores row-level security.
var ErrRLSBypass = errors.New("database role bypasses row-level security")

// VerifyRLSEnforced refuses a role that Postgres exempts from row-level security: a
// superuser, a BYPASSRLS role, or one that owns (or inherits from the owner of) a protected
// table. With such a role every policy is silently inert and each tenant reads the others'
// rows, so the process must not start.
func VerifyRLSEnforced(ctx context.Context, pool *pgxpool.Pool) error {
	var role string
	var exempt bool
	var owned int
	err := pool.QueryRow(ctx, `
		SELECT r.rolname, r.rolsuper OR r.rolbypassrls,
		       (SELECT count(*) FROM pg_class c
		        WHERE c.relkind IN ('r', 'p') AND c.relrowsecurity
		          AND pg_has_role(current_user, c.relowner, 'USAGE'))
		FROM pg_roles r WHERE r.rolname = current_user`).Scan(&role, &exempt, &owned)
	if err != nil {
		return fmt.Errorf("check row-level security: %w", err)
	}
	if exempt || owned > 0 {
		return fmt.Errorf("%w: connected as %q; point BASALGO_DB_URL at %s", ErrRLSBypass, role, AppRole)
	}
	return nil
}
