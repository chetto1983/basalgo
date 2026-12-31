// Package module defines what a feature gives the platform. Everything a feature owns (its
// routes, jobs, tables) lives in one directory under internal/modules.
package module

import (
	"context"
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
)

// Deps is what the platform lends to a module's routes.
type Deps struct {
	Pool   *pgxpool.Pool
	Queue  *jobs.Client
	Limits httpapi.Limiter
	// PublicURL is the address people use, with no trailing slash.
	PublicURL string
}

// Module is one feature. Only Name is required.
type Module struct {
	// Name is also the module's Postgres schema.
	Name string
	// Migrations holds NNNN_name.up.sql files that create objects in that schema only. A
	// table with a tenant_id must enable row-level security, and is exported and deleted with
	// its company: a test checks it.
	Migrations fs.FS
	// Routes runs in the API process.
	Routes func(Deps) []httpapi.Route
	// OpenAPI describes the routes under /v1/ and the events the module publishes: paths,
	// webhooks and components of an OpenAPI 3.1 document. A test compares it with Routes.
	OpenAPI []byte
	// Jobs runs in the worker process.
	Jobs func(workers *river.Workers, pool *pgxpool.Pool)
	// Forget deletes what the module keeps about a company outside our database, before the
	// company's rows go. It may run twice.
	Forget func(ctx context.Context, pool *pgxpool.Pool, tenantID string) error
	// Periodic jobs are inserted by one worker, however many there are.
	Periodic []*river.PeriodicJob
}

// Schemas lists the platform's schema, which every module may write to, and then the modules', in order.
func Schemas(modules []Module) []db.Schema {
	schemas := []db.Schema{audit.Schema()}
	for _, m := range modules {
		if m.Migrations != nil {
			schemas = append(schemas, db.Schema{Name: m.Name, Migrations: m.Migrations})
		}
	}
	return schemas
}
