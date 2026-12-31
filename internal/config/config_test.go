package config

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

func env(values map[string]string) func(string) string {
	return func(key string) string { return values[key] }
}

func TestLoadDefaults(t *testing.T) {
	cfg, err := Load(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DemoEnabled {
		t.Error("the demo must be off by default")
	}
	// Kubernetes kills a pod 30s after SIGTERM, and a cancelled job gets 5s to return.
	if total := cfg.DrainDelay + cfg.ShutdownTimeout + 5*time.Second; total > 30*time.Second {
		t.Errorf("default shutdown takes %s, more than the 30s Kubernetes allows", total)
	}
}

func TestLoadReportsEveryMalformedValue(t *testing.T) {
	bad := map[string]string{
		"BASALGO_DB_MAX_CONNS":       "0",
		"BASALGO_WORKER_CONCURRENCY": "4294967296",
		"BASALGO_DRAIN_DELAY":        "-1s",
		"BASALGO_SHUTDOWN_TIMEOUT":   "15",
		"BASALGO_DEMO_ENABLED":       "si",
		"BASALGO_PROXY_HOPS":         "-1",
		"BASALGO_PUBLIC_URL":         "http://app.example.com",
	}
	_, err := Load(env(bad))
	if err == nil {
		t.Fatal("malformed values accepted")
	}
	for key := range bad {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not name %s: %v", key, err)
		}
	}
}

func TestRequireNamesEveryMissingVariable(t *testing.T) {
	err := Require("A", "", "B", "set", "C", "")
	if err == nil || err.Error() != "A is required\nC is required" {
		t.Fatalf("Require = %v", err)
	}
	if err := Require("A", "set"); err != nil {
		t.Fatal(err)
	}
}

func TestPublicURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://app.example.com":      "https://app.example.com",
		"https://app.example.com/":     "https://app.example.com",
		"http://localhost:8080":        "http://localhost:8080",
		"https://app.example.com/path": "",
		"https://192.0.2.1":            "",
		"http://localhost.example.com": "",
		"app.example.com":              "",
	} {
		cfg, err := Load(env(map[string]string{"BASALGO_PUBLIC_URL": raw}))
		if cfg.PublicURL != want || (err == nil) != (want != "") {
			t.Errorf("%s = %q, %v", raw, cfg.PublicURL, err)
		}
	}
}

func TestStripe(t *testing.T) {
	good := map[string]string{
		"BASALGO_STRIPE_SECRET_KEY": "sk_test_x", "BASALGO_STRIPE_WEBHOOK_SECRET": "whsec_x",
		"BASALGO_STRIPE_PRODUCTS": "pro=prod_1, team=prod_2", "BASALGO_STRIPE_SELLER": "stripe",
	}
	cfg, err := Load(env(good))
	if err != nil || !cfg.Stripe.Managed || len(cfg.Stripe.Products) != 2 || cfg.Stripe.Products["team"] != "prod_2" {
		t.Fatalf("stripe = %+v, %v", cfg.Stripe, err)
	}
	for key, value := range map[string]string{
		"BASALGO_STRIPE_WEBHOOK_SECRET": "",
		"BASALGO_STRIPE_PRODUCTS":       "prod_1",
		"BASALGO_STRIPE_SELLER":         "",
	} {
		bad := maps.Clone(good)
		bad[key] = value
		if _, err := Load(env(bad)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%q: %v", key, value, err)
		}
	}
	if _, err := Load(env(map[string]string{})); err != nil {
		t.Errorf("without Stripe: %v", err)
	}
}

func TestOIDCProviders(t *testing.T) {
	good := map[string]string{
		"BASALGO_OIDC":                      "google, work",
		"BASALGO_OIDC_GOOGLE_ISSUER":        "https://accounts.google.com",
		"BASALGO_OIDC_GOOGLE_CLIENT_ID":     "id",
		"BASALGO_OIDC_GOOGLE_CLIENT_SECRET": "x",
		"BASALGO_OIDC_WORK_ISSUER":          "https://id.example.com",
		"BASALGO_OIDC_WORK_CLIENT_ID":       "id",
		"BASALGO_OIDC_WORK_CLIENT_SECRET":   "x",
		"BASALGO_OIDC_WORK_LABEL":           "Work account",
	}
	cfg, err := Load(env(good))
	if err != nil || len(cfg.OIDC) != 2 || cfg.OIDC[0].Label != "Google" || cfg.OIDC[1].Label != "Work account" {
		t.Fatalf("providers = %+v, %v", cfg.OIDC, err)
	}
	for key, value := range map[string]string{
		"BASALGO_OIDC":                    "google,google",
		"BASALGO_OIDC_GOOGLE_ISSUER":      "http://accounts.google.com",
		"BASALGO_OIDC_WORK_CLIENT_SECRET": "",
	} {
		bad := maps.Clone(good)
		bad[key] = value
		if _, err := Load(env(bad)); err == nil || !strings.Contains(err.Error(), key) {
			t.Errorf("%s=%q: %v", key, value, err)
		}
	}
}

func TestOperators(t *testing.T) {
	load := func(v string) ([]string, error) {
		cfg, err := Load(func(key string) string { return map[string]string{"BASALGO_OPERATORS": v}[key] })
		return cfg.Operators, err
	}
	if got, err := load(" Anna@Example.com, bruno@example.com,"); err != nil || !slices.Equal(got, []string{"anna@example.com", "bruno@example.com"}) {
		t.Errorf("operators = %v, %v", got, err)
	}
	if got, err := load("anna"); err == nil {
		t.Errorf("accepted %v", got)
	}
}
