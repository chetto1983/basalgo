package redact

import (
	"strings"
	"testing"
)

func TestStringRedactsDatabaseURLsUserinfoAndTokens(t *testing.T) {
	tests := []struct {
		name  string
		input string
		leaks []string
	}{
		{name: "database URL", input: "dial postgresql://user:pass@db.internal/app failed", leaks: []string{"user", "pass", "db.internal"}},
		{name: "generic URL userinfo", input: "GET https://alice:hunter2@example.test/path", leaks: []string{"alice", "hunter2"}},
		{name: "bearer and key", input: "bearer abc123 api_key=key-value password: swordfish", leaks: []string{"abc123", "key-value", "swordfish"}},

		{name: "redis with no user", input: "dial redis://:hunter2@cache:6379/0", leaks: []string{"hunter2", "cache"}},
		{name: "redis over TLS", input: "dial rediss://default:hunter2@cache:6379/0", leaks: []string{"hunter2", "cache"}},
		{name: "unknown scheme with no user", input: "dial nats://:hunter2@bus:4222", leaks: []string{"hunter2"}},
		{name: "migration scheme", input: "open pgx5://u:hunter2@db/app", leaks: []string{"hunter2"}},
		// Split so that secret scanners do not flag this file.
		{name: "payment secret key", input: "charge failed for sk_" + "live_abcdef1234567890ABCD", leaks: []string{"abcdef1234567890ABCD"}},
		{name: "webhook secret", input: "bad signature whsec_" + "abcdef1234567890ABCD", leaks: []string{"abcdef1234567890ABCD"}},
		{name: "authorization header", input: `curl -H "Authorization: ` + `Bearer sk-secret.tok.value" https://x`, leaks: []string{"sk-secret.tok.value"}},
		{name: "authorization basic", input: "Authorization: Basic Zm9vOmJhcg==", leaks: []string{"Zm9vOmJhcg=="}},
		{name: "openai key", input: "export OPENAI_API_KEY=" + "sk-abcd1234efgh5678ijkl", leaks: []string{"sk-abcd1234efgh5678ijkl"}},
		{name: "openrouter key", input: `--header "x: sk-or-v1abcdef1234567890ghij"`, leaks: []string{"sk-or-v1abcdef1234567890ghij"}},
		{name: "anthropic key", input: "refused sk-ant-api03-Ab_cd-EF0123456789xyz in body", leaks: []string{"sk-ant-api03-Ab_cd-EF0123456789xyz", "api03-Ab_cd"}},
		{name: "anthropic key header", input: "x-api-key: sk-ant-admin01-Zz_9-0123456789abcdef", leaks: []string{"sk-ant-admin01", "0123456789abcdef"}},
		{name: "x-api-key header value", input: "X-Api-Key: opaque.house.value/with+chars", leaks: []string{"opaque.house.value/with+chars", "with+chars"}},
		{name: "aws access key id", input: "AWS_ACCESS_KEY_ID=AKIAIOSFODNN7EXAMPLE", leaks: []string{"AKIAIOSFODNN7EXAMPLE"}},
		{name: "aws temporary key id", input: "AWS_ACCESS_KEY_ID=ASIAIOSFODNN7EXAMPLE", leaks: []string{"ASIAIOSFODNN7EXAMPLE"}},
		{name: "json credential field", input: `{"password":"hunter2","path":"a.txt"}`, leaks: []string{"hunter2"}},
		// A one-character credential is still a credential.
		{name: "json credential one char", input: `{"password":"x"}`, leaks: []string{`"x"`}},
		{name: "json credential two chars", input: `{"token":"ab"}`, leaks: []string{`"ab"`}},
		// A value cut by a length cap arrives with no closing quote.
		{name: "json credential truncated by a cap", input: `{"api_key":"live-secret-abcdef`, leaks: []string{"live-secret-abcdef"}},
		{name: "json password truncated by a cap", input: `{"password":"supersecretvalue`, leaks: []string{"supersecretvalue"}},
		{name: "query string token", input: "https://api.example.com/v1?token=abc123def456&page=2", leaks: []string{"abc123def456"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := String(test.input)
			if !strings.Contains(got, Placeholder) {
				t.Fatalf("String(%q)=%q, want redaction", test.input, got)
			}
			for _, leak := range test.leaks {
				if strings.Contains(got, leak) {
					t.Fatalf("String(%q) leaked %q in %q", test.input, leak, got)
				}
			}
		})
	}
	if got := String("ordinary message"); got != "ordinary message" {
		t.Fatalf("ordinary message changed to %q", got)
	}
}

// The key says which credential was there, and it is not itself secret.
func TestStringKeepsTheKeyName(t *testing.T) {
	got := String("api_key=key-value")
	if got != "api_key="+Placeholder {
		t.Fatalf("String dropped the key name: got %q", got)
	}
}

func TestStringCleanPassthrough(t *testing.T) {
	for _, in := range []string{
		`{"plan":"team","seats":5}`,
		`{"path":"report.xlsx","content":"col1,col2\n1,2\n"}`,
		`echo "hello world" && python3 build.py`,
		"the user asked for a summary of the Q3 numbers",
		"",
	} {
		if got := String(in); got != in {
			t.Errorf("clean string altered: String(%q) = %q", in, got)
		}
	}
}
