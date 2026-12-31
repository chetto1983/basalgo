package app

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
)

// databaseGauges asks Postgres at each scrape. When it does not answer the series is missing,
// rather than wrong. Only the worker exports them: one process is enough.
type databaseGauges struct {
	pool   *pgxpool.Pool
	gauges []databaseGauge
}

type databaseGauge struct {
	desc  *prometheus.Desc
	query string
}

func newDatabaseGauges(pool *pgxpool.Pool) databaseGauges {
	return databaseGauges{pool: pool, gauges: []databaseGauge{
		{
			prometheus.NewDesc("jobs_oldest_waiting_seconds", "How long the next job to run has been due.", nil, nil),
			// Ordered as River's index, so that a long queue does not make this slow.
			`SELECT coalesce((SELECT extract(epoch FROM now() - scheduled_at) FROM river.river_job
			 WHERE state = 'available' AND queue = 'default' ORDER BY priority, scheduled_at, id LIMIT 1), 0)::float8`,
		},
		{
			prometheus.NewDesc("wal_files_not_archived", "Postgres change files written after the last one in object storage. 1 is normal.", nil, nil),
			// The names of backup and timeline markers are not positions in the log. A backup
			// marker starts with one.
			`SELECT ((pg_current_wal_lsn() - '0/0') / setting::numeric
			   - coalesce((SELECT (pg_split_walfile_name(left(last_archived_wal, 24))).segment_number
			               FROM pg_stat_archiver WHERE last_archived_wal ~ '^[0-9A-F]{24}'), 0))::float8
			 FROM pg_settings WHERE name = 'wal_segment_size'`,
		},
	}}
}

func (g databaseGauges) Describe(out chan<- *prometheus.Desc) {
	for _, gauge := range g.gauges {
		out <- gauge.desc
	}
}

func (g databaseGauges) Collect(out chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	for _, gauge := range g.gauges {
		var value float64
		if err := g.pool.QueryRow(ctx, gauge.query).Scan(&value); err != nil {
			slog.Warn("metric not read", "metric", gauge.desc.String(), "error", err)
			continue
		}
		out <- prometheus.MustNewConstMetric(gauge.desc, prometheus.GaugeValue, value)
	}
}
