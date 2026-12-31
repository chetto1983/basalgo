// Package app runs the three commands: api, worker and migrate.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
)

const (
	startTimeout = 30 * time.Second
	probeTimeout = 2 * time.Second
	// cancelGrace is what a job gets to return once its context is cancelled.
	cancelGrace = 5 * time.Second
)

// Migrate brings the database to this build's version.
func Migrate(ctx context.Context, cfg config.Config) error {
	if err := config.Require("BASALGO_DB_MIGRATE_URL", cfg.MigrateURL); err != nil {
		return err
	}
	if cfg.BootstrapURL != "" {
		if err := config.Require("BASALGO_DB_URL", cfg.DatabaseURL); err != nil {
			return err
		}
	}
	enabled, err := modules.Enabled(cfg)
	if err != nil {
		return err
	}
	if err := db.Migrate(ctx, cfg.BootstrapURL, cfg.MigrateURL, cfg.DatabaseURL,
		module.Schemas(enabled), jobs.Migrate); err != nil {
		return err
	}
	slog.Info("schema is up to date")
	return nil
}

// API serves the public HTTP routes until ctx ends.
func API(ctx context.Context, cfg config.Config) error {
	if err := config.Require("BASALGO_REDIS_URL", cfg.RedisURL, "BASALGO_PUBLIC_URL", cfg.PublicURL); err != nil {
		return err
	}
	p, err := start(ctx, cfg)
	if err != nil {
		return err
	}
	defer p.pool.Close()

	queue, err := jobs.NewInserter(p.pool)
	if err != nil {
		return fmt.Errorf("job client: %w", err)
	}
	limits, err := limit.Open(ctx, cfg.RedisURL, p.metrics)
	if err != nil {
		return err
	}
	defer func() { _ = limits.Close() }()
	deps := module.Deps{Pool: p.pool, Queue: queue, Limits: limits, PublicURL: cfg.PublicURL}
	var routes []httpapi.Route
	for _, m := range p.modules {
		if m.Routes != nil {
			routes = append(routes, m.Routes(deps)...)
		}
	}
	handler, err := httpapi.New(httpapi.Config{
		Routes: routes, MaxInFlight: cfg.MaxInFlight, Metrics: p.metrics, Limits: limits,
		Sessions: modules.Sessions(p.pool, cfg.Operators), SessionCookie: modules.SessionCookie(cfg.PublicURL),
		ProxyHops: cfg.ProxyHops,
	})
	if err != nil {
		return err
	}
	server := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.HTTPAddr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	return p.run(ctx, failed, func(ctx context.Context) error {
		// Kubernetes removes the pod from the endpoints while it sends SIGTERM, so new
		// connections keep coming for a moment.
		time.Sleep(cfg.DrainDelay)
		ctx, cancel := context.WithTimeout(ctx, cfg.ShutdownTimeout)
		defer cancel()
		return server.Shutdown(ctx)
	})
}

// Worker runs jobs until ctx ends.
func Worker(ctx context.Context, cfg config.Config) error {
	if err := config.Require("BASALGO_SMTP_URL", cfg.SMTPURL, "BASALGO_MAIL_FROM", cfg.MailFrom); err != nil {
		return err
	}
	sender, err := mail.New(cfg.SMTPURL, cfg.MailFrom)
	if err != nil {
		return err
	}
	p, err := start(ctx, cfg)
	if err != nil {
		return err
	}
	defer p.pool.Close()

	p.metrics.MustRegister(newDatabaseGauges(p.pool))
	workers := river.NewWorkers()
	mail.AddWorker(workers, sender)
	var periodic []*river.PeriodicJob
	for _, m := range p.modules {
		if m.Jobs != nil {
			m.Jobs(workers, p.pool)
		}
		periodic = append(periodic, m.Periodic...)
	}
	client, err := jobs.NewWorker(p.pool, workers, periodic, cfg.WorkerConcurrency, cfg.ShutdownTimeout, p.metrics)
	if err != nil {
		return fmt.Errorf("job client: %w", err)
	}
	// Not ctx: the signal must stop fetching, not the jobs in progress.
	if err := client.Start(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("start worker: %w", err)
	}
	return p.run(ctx, nil, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, cfg.ShutdownTimeout+cancelGrace)
		defer cancel()
		return client.Stop(ctx)
	})
}

// process is what the API and the worker have in common: the database, the metrics and the
// admin listener with the probes.
type process struct {
	modules  []module.Module
	pool     *pgxpool.Pool
	metrics  *prometheus.Registry
	admin    *http.Server
	listener net.Listener
	draining atomic.Bool
}

func start(ctx context.Context, cfg config.Config) (*process, error) {
	if err := config.Require("BASALGO_DB_URL", cfg.DatabaseURL); err != nil {
		return nil, err
	}
	enabled, err := modules.Enabled(cfg)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	pool, err := db.Open(ctx, cfg.DatabaseURL, cfg.DatabaseMaxConns)
	if err != nil {
		return nil, err
	}
	checkSchemas := func(ctx context.Context, pool *pgxpool.Pool) error {
		return db.CheckMigrated(ctx, pool, module.Schemas(enabled))
	}
	for _, check := range []db.Step{db.VerifyRLSEnforced, checkSchemas, jobs.CheckMigrated} {
		if err := check(ctx, pool); err != nil {
			pool.Close()
			return nil, err
		}
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.AdminAddr)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("listen for probes: %w", err)
	}

	p := &process{modules: enabled, pool: pool, metrics: prometheus.NewRegistry(), listener: listener}
	p.metrics.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		poolGauge("db_pool_acquired_connections", "Database connections in use.",
			func() float64 { return float64(pool.Stat().AcquiredConns()) }),
		poolGauge("db_pool_max_connections", "Database connections this process may open.",
			func() float64 { return float64(pool.Stat().MaxConns()) }))
	mux := http.NewServeMux()
	// Liveness never looks at the database: restarting a pod does not repair it.
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok\n")) })
	mux.HandleFunc("GET /readyz", p.ready)
	mux.Handle("GET /metrics", promhttp.HandlerFor(p.metrics, promhttp.HandlerOpts{}))
	p.admin = &http.Server{Handler: mux, ReadTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second}
	return p, nil
}

func poolGauge(name, help string, value func() float64) prometheus.Collector {
	return prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: name, Help: help}, value)
}

func (p *process) ready(w http.ResponseWriter, r *http.Request) {
	if p.draining.Load() {
		http.Error(w, "draining", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), probeTimeout)
	defer cancel()
	if err := p.pool.Ping(ctx); err != nil {
		slog.Warn("not ready", "error", err)
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte("ok\n"))
}

// run serves the probes until ctx ends or a listener fails, then calls stop. The admin
// listener closes last, so the drain can be observed.
func (p *process) run(ctx context.Context, failed <-chan error, stop func(context.Context) error) error {
	adminFailed := make(chan error, 1)
	go func() { adminFailed <- p.admin.Serve(p.listener) }()
	slog.Info("ready", "admin", p.listener.Addr().String())

	var err error
	select {
	case <-ctx.Done():
		slog.Info("stopping")
	case err = <-failed:
	case err = <-adminFailed:
	}
	p.draining.Store(true)
	if stopErr := stop(context.WithoutCancel(ctx)); stopErr != nil {
		err = errors.Join(err, fmt.Errorf("stop: %w", stopErr))
	}
	_ = p.admin.Close()
	return err
}
