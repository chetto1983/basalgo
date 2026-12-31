// Package config reads every BASALGO_* variable once, at the process edge.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"time"
)

// Config is the whole runtime configuration.
type Config struct {
	DatabaseURL string
	// MigrateURL and BootstrapURL are read by `basalgo migrate` only.
	MigrateURL   string
	BootstrapURL string

	// RedisURL is read by the API, SMTPURL and MailFrom by the worker.
	RedisURL string
	SMTPURL  string
	MailFrom string
	// PublicURL is the address people open, with no trailing slash.
	PublicURL string
	// ProxyHops is how many proxies in front of the API append to X-Forwarded-For. A wrong
	// number lets clients invent their address, or makes all of them share one.
	ProxyHops int

	DatabaseMaxConns int
	HTTPAddr         string
	AdminAddr        string
	// WorkerConcurrency also caps throughput: River fetches at most this many jobs every
	// 100ms, so 100 allows about 1000 short jobs a second.
	WorkerConcurrency int
	// MaxInFlight caps the requests one API process works on. Past it, requests wait
	// briefly and are then refused with 503.
	MaxInFlight int
	// DrainDelay keeps the API serving after SIGTERM while load balancers drop the pod.
	DrainDelay      time.Duration
	ShutdownTimeout time.Duration
	DemoEnabled     bool
}

// Load reads the variables through getenv. It reports every malformed value at once and
// leaves the check for required ones to Require, because each command needs a different set.
func Load(getenv func(string) string) (Config, error) {
	r := reader{getenv: getenv}
	cfg := Config{
		DatabaseURL:       getenv("BASALGO_DB_URL"),
		MigrateURL:        getenv("BASALGO_DB_MIGRATE_URL"),
		BootstrapURL:      getenv("BASALGO_DB_BOOTSTRAP_URL"),
		RedisURL:          getenv("BASALGO_REDIS_URL"),
		SMTPURL:           getenv("BASALGO_SMTP_URL"),
		MailFrom:          getenv("BASALGO_MAIL_FROM"),
		PublicURL:         r.publicURL("BASALGO_PUBLIC_URL"),
		ProxyHops:         r.integer("BASALGO_PROXY_HOPS", 0, 0),
		HTTPAddr:          r.text("BASALGO_HTTP_ADDR", ":8080"),
		AdminAddr:         r.text("BASALGO_ADMIN_ADDR", ":9090"),
		DatabaseMaxConns:  r.integer("BASALGO_DB_MAX_CONNS", 10, 1),
		WorkerConcurrency: r.integer("BASALGO_WORKER_CONCURRENCY", 100, 1),
		MaxInFlight:       r.integer("BASALGO_MAX_IN_FLIGHT", 96, 1),
		DrainDelay:        r.duration("BASALGO_DRAIN_DELAY", 5*time.Second),
		ShutdownTimeout:   r.duration("BASALGO_SHUTDOWN_TIMEOUT", 15*time.Second),
		DemoEnabled:       r.boolean("BASALGO_DEMO_ENABLED"),
	}
	return cfg, errors.Join(r.errs...)
}

// FromEnv loads the configuration from the process environment.
func FromEnv() (Config, error) { return Load(os.Getenv) }

// Require fails when a variable a command depends on is empty. It takes name, value pairs.
func Require(pairs ...string) error {
	var errs []error
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			errs = append(errs, fmt.Errorf("%s is required", pairs[i]))
		}
	}
	return errors.Join(errs...)
}

type reader struct {
	getenv func(string) string
	errs   []error
}

func (r *reader) text(key, fallback string) string {
	if v := r.getenv(key); v != "" {
		return v
	}
	return fallback
}

// publicURL accepts plain HTTP only on this machine, because session cookies travel on it.
func (r *reader) publicURL(key string) string {
	raw := r.getenv(key)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.User == nil &&
		(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1")) {
		return u.Scheme + "://" + u.Host
	}
	r.errs = append(r.errs, fmt.Errorf("%s must be https://host, or http://localhost", key))
	return ""
}

func (r *reader) integer(key string, fallback, least int) int {
	raw := r.getenv(key)
	if raw == "" {
		return fallback
	}
	// Bounded so that it fits the int32 pgx takes.
	n, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || n < int64(least) {
		r.errs = append(r.errs, fmt.Errorf("%s must be an integer from %d", key, least))
		return fallback
	}
	return int(n)
}

func (r *reader) duration(key string, fallback time.Duration) time.Duration {
	raw := r.getenv(key)
	if raw == "" {
		return fallback
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		r.errs = append(r.errs, fmt.Errorf("%s must be a duration such as 15s", key))
		return fallback
	}
	return d
}

func (r *reader) boolean(key string) bool {
	raw := r.getenv(key)
	if raw == "" {
		return false
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		r.errs = append(r.errs, fmt.Errorf("%s must be true or false", key))
	}
	return b
}
