package config

import (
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
		t.Error("the unauthenticated demo must be off by default")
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
