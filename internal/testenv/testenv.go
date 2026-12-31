// Package testenv tells a test that its environment is missing. The test skips on a
// developer's machine and fails under $CI, where a skipped tier would look green while
// checking nothing.
package testenv

import (
	"os"
	"strings"
	"testing"
)

// Require returns the environment variable key, or ends the test when it is blank.
func Require(t testing.TB, key string) string {
	t.Helper()
	value := os.Getenv(key)
	if strings.TrimSpace(value) != "" {
		return value
	}
	if strings.TrimSpace(os.Getenv("CI")) != "" {
		t.Fatalf("%s is unset; $CI is set, so this fails instead of skipping", key)
	}
	t.Skipf("%s is unset", key)
	return ""
}
