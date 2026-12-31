// Package jobs configures River, the Postgres job queue. The API inserts a job in the same
// transaction as the data it is about; only the worker process runs it.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
	"github.com/riverqueue/river/rivertype"

	"github.com/chetto1983/basalgo/internal/db"
)

const schema = "river"

// OutsideQueue is for jobs that wait for other people's servers. It has workers of its own,
// so slow ones cannot keep our emails waiting.
const OutsideQueue = "outside"

const outsideWorkers = 20

// Client inserts jobs, and works them when NewWorker built it.
type Client = river.Client[pgx.Tx]

// NewInserter returns a client that can only insert.
func NewInserter(pool *pgxpool.Pool) (*Client, error) {
	return river.NewClient(riverpgxv5.New(pool), &river.Config{Schema: schema, Logger: slog.Default()})
}

// NewWorker returns a client that runs up to concurrency jobs at once. After softStop from
// the start of a shutdown it cancels the jobs still running; River retries them.
func NewWorker(pool *pgxpool.Pool, workers *river.Workers, periodic []*river.PeriodicJob, concurrency int, softStop time.Duration, metrics prometheus.Registerer) (*Client, error) {
	duration := prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "job_duration_seconds",
		Help:    "Time spent in one attempt of a job, by kind and result.",
		Buckets: []float64{.001, .005, .01, .05, .1, .5, 1, 5, 10, 30, 60},
	}, []string{"kind", "result"})
	metrics.MustRegister(duration)
	return river.NewClient(riverpgxv5.New(pool), &river.Config{
		Schema:          schema,
		Logger:          slog.Default(),
		Queues:          map[string]river.QueueConfig{river.QueueDefault: {MaxWorkers: concurrency}, OutsideQueue: {MaxWorkers: outsideWorkers}},
		SoftStopTimeout: softStop,
		Workers:         workers,
		PeriodicJobs:    periodic,
		Middleware: []rivertype.Middleware{river.WorkerMiddlewareFunc(
			func(ctx context.Context, job *rivertype.JobRow, work func(context.Context) error) error {
				start := time.Now()
				result := "panic"
				defer func() { duration.WithLabelValues(job.Kind, result).Observe(time.Since(start).Seconds()) }()
				err := work(ctx)
				result = "ok"
				if _, again := errors.AsType[*river.JobSnoozeError](err); again {
					result = "ok" // the job itself chose to go on later
				} else if err != nil {
					result = "error"
				}
				return err
			})},
	})
}

// Migrate is the db.Step that creates River's tables and lets the application use them.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if _, err := pool.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS `+schema); err != nil {
		return fmt.Errorf("create river schema: %w", err)
	}
	migrator, err := newMigrator(pool)
	if err != nil {
		return err
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, nil); err != nil {
		return fmt.Errorf("river migrations: %w", err)
	}
	if _, err := pool.Exec(ctx, fmt.Sprintf(`
		GRANT USAGE ON SCHEMA %[1]s TO %[2]s;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA %[1]s TO %[2]s;
		GRANT USAGE ON ALL SEQUENCES IN SCHEMA %[1]s TO %[2]s`, schema, db.AppRole)); err != nil {
		return fmt.Errorf("grant river access: %w", err)
	}
	return nil
}

// CheckMigrated fails when a River migration this build needs is missing.
func CheckMigrated(ctx context.Context, pool *pgxpool.Pool) error {
	migrator, err := newMigrator(pool)
	if err != nil {
		return err
	}
	result, err := migrator.Validate(ctx, nil)
	if err != nil {
		return fmt.Errorf("check river schema: %w", err)
	}
	if !result.OK {
		return fmt.Errorf("river schema: %s: run `basalgo migrate`", strings.Join(result.Messages, "; "))
	}
	return nil
}

func newMigrator(pool *pgxpool.Pool) (*rivermigrate.Migrator[pgx.Tx], error) {
	m, err := rivermigrate.New(riverpgxv5.New(pool), &rivermigrate.Config{Schema: schema, Logger: slog.Default()})
	if err != nil {
		return nil, fmt.Errorf("river migrator: %w", err)
	}
	return m, nil
}
