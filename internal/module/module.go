// Package module defines what a feature gives the platform. Everything a feature owns (its
// routes, jobs, tables) lives in one directory under internal/modules.
package module

import (
	"io/fs"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
)

// Module is one feature. Only Name is required.
type Module struct {
	// Name is also the module's Postgres schema.
	Name string
	// Migrations holds NNNN_name.up.sql files that create objects in that schema only.
	Migrations fs.FS
	// Routes runs in the API process.
	Routes func(pool *pgxpool.Pool, queue *jobs.Client) []httpapi.Route
	// Jobs runs in the worker process.
	Jobs func(workers *river.Workers, pool *pgxpool.Pool)
}

// Schemas lists the schemas of the modules that have one, in order.
func Schemas(modules []Module) []db.Schema {
	var schemas []db.Schema
	for _, m := range modules {
		if m.Migrations != nil {
			schemas = append(schemas, db.Schema{Name: m.Name, Migrations: m.Migrations})
		}
	}
	return schemas
}
