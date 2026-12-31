// Package config reads every BASALGO_* variable once, at the process edge.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

	// OIDC lists the providers people may sign in with. Only the API uses it.
	OIDC []OIDCProvider
	// Operators are the addresses of those who run the product. Only the API uses them.
	Operators []string
	// Stripe is read by the API and the worker. Without a key nothing is sold.
	Stripe Stripe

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
	// WebhooksAllowPrivate lets webhooks reach private addresses, for tests on one machine.
	WebhooksAllowPrivate bool
}

// OIDCProvider is an outside service that signs people in.
type OIDCProvider struct {
	// Name is part of the callback address registered with the provider.
	Name                           string
	Label                          string
	Issuer, ClientID, ClientSecret string
}

// Stripe is the account that receives the payments.
type Stripe struct {
	SecretKey, WebhookSecret string
	// Products maps each paid plan to a product in Stripe.
	Products map[string]string
	// Managed makes Stripe the seller, which then owes the VAT.
	Managed bool
	// APIURL replaces Stripe's address in tests.
	APIURL string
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
		OIDC:              r.providers("BASALGO_OIDC"),
		Operators:         r.addresses("BASALGO_OPERATORS"),
		Stripe:            r.stripe(),
		ProxyHops:         r.integer("BASALGO_PROXY_HOPS", 0, 0),
		HTTPAddr:          r.text("BASALGO_HTTP_ADDR", ":8080"),
		AdminAddr:         r.text("BASALGO_ADMIN_ADDR", ":9090"),
		DatabaseMaxConns:  r.integer("BASALGO_DB_MAX_CONNS", 10, 1),
		WorkerConcurrency: r.integer("BASALGO_WORKER_CONCURRENCY", 100, 1),
		MaxInFlight:       r.integer("BASALGO_MAX_IN_FLIGHT", 96, 1),
		DrainDelay:        r.duration("BASALGO_DRAIN_DELAY", 5*time.Second),
		ShutdownTimeout:   r.duration("BASALGO_SHUTDOWN_TIMEOUT", 15*time.Second),
		DemoEnabled:       r.boolean("BASALGO_DEMO_ENABLED"),

		WebhooksAllowPrivate: r.boolean("BASALGO_WEBHOOKS_ALLOW_PRIVATE"),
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

var providerName = regexp.MustCompile(`^[a-z][a-z0-9]{0,30}$`)

// providers reads the names from key, then the settings of each: for "google",
// BASALGO_OIDC_GOOGLE_ISSUER and so on.
func (r *reader) providers(key string) []OIDCProvider {
	var found []OIDCProvider
	for name := range strings.SplitSeq(r.getenv(key), ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if !providerName.MatchString(name) || slices.ContainsFunc(found, func(p OIDCProvider) bool { return p.Name == name }) {
			r.errs = append(r.errs, fmt.Errorf("%s must list different names of lower-case letters and digits", key))
			return nil
		}
		prefix := key + "_" + strings.ToUpper(name) + "_"
		p := OIDCProvider{
			Name: name, Label: r.text(prefix+"LABEL", strings.ToUpper(name[:1])+name[1:]),
			Issuer: r.getenv(prefix + "ISSUER"), ClientID: r.getenv(prefix + "CLIENT_ID"), ClientSecret: r.getenv(prefix + "CLIENT_SECRET"),
		}
		if err := Require(prefix+"ISSUER", p.Issuer, prefix+"CLIENT_ID", p.ClientID, prefix+"CLIENT_SECRET", p.ClientSecret); err != nil {
			r.errs = append(r.errs, err)
		} else if !httpsOrLocal(p.Issuer) {
			r.errs = append(r.errs, fmt.Errorf("%sISSUER must be an https URL", prefix))
		}
		found = append(found, p)
	}
	return found
}

func (r *reader) addresses(key string) []string {
	var found []string
	for raw := range strings.SplitSeq(r.getenv(key), ",") {
		address := strings.ToLower(strings.TrimSpace(raw))
		if address == "" {
			continue
		}
		if parsed, err := mail.ParseAddress(address); err != nil || parsed.Address != address {
			r.errs = append(r.errs, fmt.Errorf("%s must list email addresses", key))
			return nil
		}
		found = append(found, address)
	}
	return found
}

func (r *reader) stripe() Stripe {
	s := Stripe{
		SecretKey: r.getenv("BASALGO_STRIPE_SECRET_KEY"), WebhookSecret: r.getenv("BASALGO_STRIPE_WEBHOOK_SECRET"),
		Products: map[string]string{}, APIURL: r.getenv("BASALGO_STRIPE_API_URL"),
	}
	if s.SecretKey == "" {
		return s
	}
	if err := Require("BASALGO_STRIPE_WEBHOOK_SECRET", s.WebhookSecret); err != nil {
		r.errs = append(r.errs, err)
	}
	for pair := range strings.SplitSeq(r.getenv("BASALGO_STRIPE_PRODUCTS"), ",") {
		plan, product, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || plan == "" || product == "" {
			r.errs = append(r.errs, errors.New("BASALGO_STRIPE_PRODUCTS must look like pro=prod_123,team=prod_456"))
			break
		}
		s.Products[plan] = product
	}
	switch r.getenv("BASALGO_STRIPE_SELLER") {
	case "self":
	case "stripe":
		s.Managed = true
	default:
		// It decides who owes the VAT, so there is no default.
		r.errs = append(r.errs, errors.New("BASALGO_STRIPE_SELLER must be self or stripe"))
	}
	return s
}

// httpsOrLocal accepts plain HTTP only on this machine.
func httpsOrLocal(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" &&
		(u.Scheme == "https" || u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"))
}

// publicURL reads an address without a path. Session cookies travel on it.
func (r *reader) publicURL(key string) string {
	raw := r.getenv(key)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err == nil && httpsOrLocal(raw) && (u.Path == "" || u.Path == "/") && u.RawQuery == "" && u.User == nil &&
		net.ParseIP(u.Hostname()) == nil { // passkeys belong to a name
		return u.Scheme + "://" + u.Host
	}
	r.errs = append(r.errs, fmt.Errorf("%s must be https://name, or http://localhost", key))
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
