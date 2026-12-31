package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"regexp"
	"strings"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5" // registers the pgx5 scheme
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/redact"
	"github.com/chetto1983/basalgo/internal/wait"
)

// Schema is a Postgres schema with its own migrations and its own version, so that a module
// can be added or removed without renumbering anyone else's.
type Schema struct {
	Name       string
	Migrations fs.FS
}

var schemaName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

const trackerTable = "schema_migrations"

// migrationLock is the advisory lock key for the whole migrate run: "BASALGO1" in ASCII.
const migrationLock int64 = 0x424153414C474F31

// Step is extra schema work done under the migration lock, after the SQL migrations.
type Step func(ctx context.Context, pool *pgxpool.Pool) error

// Migrate brings every schema to this build's version, in order. Concurrent runs wait for each other.
// bootstrapURL is a superuser and may be empty: then both roles must already exist.
func Migrate(ctx context.Context, bootstrapURL, migrateURL, appURL string, schemas []Schema, steps ...Step) error {
	for _, s := range schemas {
		if !schemaName.MatchString(s.Name) {
			return fmt.Errorf("%q cannot be a schema name", s.Name)
		}
	}
	lockURL := bootstrapURL
	if lockURL == "" {
		lockURL = migrateURL
	}
	var lock *pgx.Conn
	err := wait.Until(ctx, starting, func(ctx context.Context) (err error) {
		lock, err = pgx.Connect(ctx, lockURL)
		return err
	})
	if err != nil {
		return errors.New("migration lock: " + redact.Error(err))
	}
	// Closing the session releases the lock, also when the process dies.
	defer func() { _ = lock.Close(context.WithoutCancel(ctx)) }()
	if _, err := lock.Exec(ctx, `SELECT pg_advisory_lock($1)`, migrationLock); err != nil {
		return fmt.Errorf("migration lock: %w", err)
	}

	if bootstrapURL != "" {
		if err := ensureRoles(ctx, lock, migrateURL, appURL); err != nil {
			return err
		}
	}
	pool, err := Open(ctx, migrateURL, 2)
	if err != nil {
		return err
	}
	defer pool.Close()
	for _, schema := range schemas {
		if err := migrateSchema(ctx, pool, migrateURL, schema); err != nil {
			return fmt.Errorf("schema %s: %w", schema.Name, err)
		}
	}
	for _, step := range steps {
		if err := step(ctx, pool); err != nil {
			return err
		}
	}
	return nil
}

func migrateSchema(ctx context.Context, pool *pgxpool.Pool, migrateURL string, schema Schema) error {
	if _, err := pool.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+schema.Name); err != nil {
		return fmt.Errorf("create: %w", err)
	}
	if err := applyMigrations(ctx, migrateURL, schema); err != nil {
		return err
	}
	// The API and the worker read the tracker at start, and never write it.
	if _, err := pool.Exec(ctx, fmt.Sprintf(`GRANT USAGE ON SCHEMA %[1]s TO %[2]s;
		GRANT SELECT ON %[1]s.%[3]s TO %[2]s`, schema.Name, AppRole, trackerTable)); err != nil {
		return fmt.Errorf("grant tracker access: %w", err)
	}
	return nil
}

func applyMigrations(ctx context.Context, migrateURL string, schema Schema) error {
	src, err := iofs.New(schema.Migrations, ".")
	if err != nil {
		return fmt.Errorf("embedded migrations: %w", err)
	}
	target, err := url.Parse(migrateURL)
	if err != nil {
		return errors.New("migrate url: " + redact.Error(err))
	}
	target.Scheme = "pgx5"
	query := target.Query()
	query.Set("x-migrations-table", fmt.Sprintf("%q.%q", schema.Name, trackerTable))
	query.Set("x-migrations-table-quoted", "true")
	target.RawQuery = query.Encode()

	m, err := migrate.NewWithSourceInstance("iofs", src, target.String())
	if err != nil {
		return errors.New("open migrator: " + redact.Error(err))
	}
	defer func() { _, _ = m.Close() }()
	// Up does not take a context. On a signal it stops after the migration in progress, and
	// returns nil although more may be pending, hence the ctx check below.
	stop := context.AfterFunc(ctx, func() { m.GracefulStop <- true })
	defer stop()
	if err := m.Up(); err != nil && !errors.Is(err, migrate.ErrNoChange) {
		return errors.New("apply migrations: " + redact.Error(err))
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("migrations interrupted: %w", err)
	}
	return nil
}

// CheckMigrated fails unless every schema is clean and at least at this build's version. A
// newer schema is accepted, so old pods keep running while a rollout migrates first. That
// makes every migration's contract: the previous release must still work after it.
func CheckMigrated(ctx context.Context, pool *pgxpool.Pool, schemas []Schema) error {
	for _, schema := range schemas {
		src, err := iofs.New(schema.Migrations, ".")
		if err != nil {
			return fmt.Errorf("schema %s: embedded migrations: %w", schema.Name, err)
		}
		want, err := lastVersion(src)
		if err != nil {
			return fmt.Errorf("schema %s: %w", schema.Name, err)
		}
		var version uint
		var dirty bool
		tracker := pgx.Identifier{schema.Name, trackerTable}.Sanitize()
		if err := pool.QueryRow(ctx, `SELECT version, dirty FROM `+tracker).Scan(&version, &dirty); err != nil {
			return fmt.Errorf("schema %s: read version (has `basalgo migrate` run?): %w", schema.Name, err)
		}
		if dirty || version < want {
			return fmt.Errorf("schema %s is at version %d (dirty=%t), this build needs %d: run `basalgo migrate`",
				schema.Name, version, dirty, want)
		}
	}
	return nil
}

func lastVersion(src source.Driver) (uint, error) {
	version, err := src.First()
	if err != nil {
		return 0, fmt.Errorf("first migration: %w", err)
	}
	for {
		next, err := src.Next(version)
		if errors.Is(err, fs.ErrNotExist) {
			return version, nil
		}
		if err != nil {
			return 0, fmt.Errorf("migration after %d: %w", version, err)
		}
		version = next
	}
}

// ensureRoles creates both roles, or resets their passwords to the ones in the URLs, and
// lets the migrate role create schemas.
func ensureRoles(ctx context.Context, conn *pgx.Conn, migrateURL, appURL string) error {
	for _, r := range []struct{ role, url string }{{MigrateRole, migrateURL}, {AppRole, appURL}} {
		cfg, err := pgx.ParseConfig(r.url)
		if err != nil {
			return errors.New("role " + r.role + ": " + redact.Error(err))
		}
		if cfg.User != r.role || cfg.Password == "" {
			return fmt.Errorf("the url for %s must name that role and carry a password", r.role)
		}
		if err := ensureLogin(ctx, conn, r.role, cfg.Password); err != nil {
			return err
		}
	}
	database := pgx.Identifier{conn.Config().Database}.Sanitize()
	if _, err := conn.Exec(ctx, `GRANT CREATE ON DATABASE `+database+` TO `+MigrateRole); err != nil {
		return fmt.Errorf("grant create: %w", err)
	}
	return nil
}

func ensureLogin(ctx context.Context, conn *pgx.Conn, role, password string) error {
	var exists bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_roles WHERE rolname = $1)`, role).Scan(&exists); err != nil {
		return fmt.Errorf("look up role %s: %w", role, err)
	}
	verb := "CREATE"
	if exists {
		verb = "ALTER"
	}
	// CREATE ROLE takes no bound parameters, so Postgres quotes the literal itself.
	var literal string
	if err := conn.QueryRow(ctx, `SELECT quote_literal($1::text)`, password).Scan(&literal); err != nil {
		return fmt.Errorf("quote password of %s: %w", role, err)
	}
	if _, err := conn.Exec(ctx, verb+` ROLE `+role+` WITH LOGIN PASSWORD `+literal); err != nil {
		return errors.New("ensure role " + role + ": " + strings.ReplaceAll(err.Error(), password, redact.Placeholder))
	}
	return nil
}
