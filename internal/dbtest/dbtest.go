//go:build integration

// Package dbtest gives each integration test its own migrated database.
package dbtest

import (
	"context"
	"crypto/rand"
	"net/url"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/testenv"
)

// Database holds the URLs of a disposable database, one per role.
type Database struct{ Bootstrap, Migrate, App string }

// Empty creates a database with no schema, and drops it when the test ends. It connects to
// the server in BASALGO_TEST_POSTGRES_URL as a superuser and touches no existing database.
func Empty(t *testing.T) Database {
	t.Helper()
	server := testenv.Require(t, "BASALGO_TEST_POSTGRES_URL")
	name := "basalgo_test_" + strings.ToLower(rand.Text()[:12])
	exec(t, server, `CREATE DATABASE `+name)
	t.Cleanup(func() { exec(t, server, `DROP DATABASE `+name+` WITH (FORCE)`) })

	as := func(user *url.Userinfo) string {
		u, err := url.Parse(server)
		if err != nil {
			t.Fatal("BASALGO_TEST_POSTGRES_URL is not a URL")
		}
		u.Path = "/" + name
		if user != nil {
			u.User = user
		}
		return u.String()
	}
	return Database{
		Bootstrap: as(nil),
		Migrate:   as(url.UserPassword(db.MigrateRole, "test-only")),
		App:       as(url.UserPassword(db.AppRole, "test-only")),
	}
}

// Migrated is Empty plus the job queue and the given schemas.
func Migrated(t *testing.T, schemas ...db.Schema) Database {
	t.Helper()
	d := Empty(t)
	d.migrate(t, schemas)
	return d
}

// Roles belong to the server, not to one database, so packages testing in parallel take turns.
func (d Database) migrate(t *testing.T, schemas []db.Schema) {
	t.Helper()
	ctx := context.Background()
	turn, err := pgx.Connect(ctx, testenv.Require(t, "BASALGO_TEST_POSTGRES_URL"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = turn.Close(ctx) }()
	if _, err := turn.Exec(ctx, `SELECT pg_advisory_lock(1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, d.Bootstrap, d.Migrate, d.App, schemas, jobs.Migrate); err != nil {
		t.Fatalf("migrate: %v", err)
	}
}

// Open connects with one of the URLs and closes the pool when the test ends.
func Open(t *testing.T, url string) *pgxpool.Pool {
	t.Helper()
	pool, err := db.Open(context.Background(), url, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func exec(t *testing.T, server, statement string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), server)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close(context.Background()) }()
	if _, err := conn.Exec(context.Background(), statement); err != nil {
		t.Fatal(err)
	}
}
