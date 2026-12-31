package accounts

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/oidctest"
)

// claimsFrom goes through a whole sign-in at fake.
func claimsFrom(t *testing.T, fake *oidctest.Provider, p *provider) (claims, error) {
	t.Helper()
	a := newAttempt()
	address, err := p.leave(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	fake.Approve(address)
	return p.claims(t.Context(), a, "good")
}

func providerAt(issuer string) *provider {
	return newProvider(config.OIDCProvider{Name: "test", Label: "Test", Issuer: issuer,
		ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret}, "http://localhost:8080")
}

func TestTokensThatMustBeRefused(t *testing.T) {
	fake := oidctest.New(t)
	p := providerAt(fake.URL)
	if got, err := claimsFrom(t, fake, p); err != nil || got.Subject != "person-1" {
		t.Fatalf("a correct token = %+v, %v", got, err)
	}
	for name, wrong := range map[string]map[string]any{
		"another application": {"aud": "someone-else"},
		"another issuer":      {"iss": "https://evil.example.com"},
		"another sign-in":     {"nonce": "replayed"},
		"no nonce":            {"nonce": nil},
		"expired":             {"exp": time.Now().Add(-time.Hour).Unix()},
		"no subject":          {"sub": nil},
	} {
		fake.Claims = wrong
		if got, err := claimsFrom(t, fake, p); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
	fake.Claims, fake.ForgeSignature = nil, true
	if got, err := claimsFrom(t, fake, p); err == nil {
		t.Errorf("forged signature: accepted %+v", got)
	}
}

func TestOnlyAPlainTrueVouchesForTheAddress(t *testing.T) {
	fake := oidctest.New(t)
	p := providerAt(fake.URL)
	for _, tc := range []struct {
		claim any
		want  bool
	}{{true, true}, {false, false}, {nil, false}, {"true", false}, {1, false}} {
		fake.Claims = map[string]any{"email": "a@example.com", "email_verified": tc.claim}
		if got, err := claimsFrom(t, fake, p); err != nil || got.Verified != tc.want {
			t.Errorf("%v = %t, %v", tc.claim, got.Verified, err)
		}
	}
}

// redirect sends every request to the fake, whatever host it names.
type redirect struct{ to *url.URL }

func (rt redirect) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = rt.to.Scheme, rt.to.Host
	return http.DefaultTransport.RoundTrip(r)
}

func TestMicrosoftForEveryCompany(t *testing.T) {
	const tenant, other = "9188040d-6c67-4c5b-b112-36a304b66dad", "11111111-1111-1111-1111-111111111111"
	issuer := func(id string) string { return strings.Replace(microsoftTenant, "{tenantid}", id, 1) }
	fake := oidctest.New(t)
	fake.Issuer = microsoftTenant
	p := providerAt("https://login.microsoftonline.com/common/v2.0")
	to, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	p.client.Transport = redirect{to}

	fake.Claims = map[string]any{"iss": issuer(tenant), "tid": tenant}
	if got, err := claimsFrom(t, fake, p); err != nil || got.Issuer != issuer(tenant) {
		t.Fatalf("a Microsoft tenant = %+v, %v", got, err)
	}
	for name, wrong := range map[string]map[string]any{
		"issuer of another tenant": {"iss": issuer(other), "tid": tenant},
		"no tenant":                {"iss": issuer(tenant)},
		"tenant that is not an id": {"iss": issuer("x"), "tid": "x"},
		"not Microsoft":            {"iss": "https://evil.example.com/" + tenant + "/v2.0", "tid": tenant},
	} {
		fake.Claims = wrong
		if got, err := claimsFrom(t, fake, p); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}
}

func TestSlowProviderCannotFillTheAPI(t *testing.T) {
	p := providerAt("http://127.0.0.1:1")
	for range busyProviders {
		p.busy <- struct{}{}
	}
	if _, err := p.leave(t.Context(), newAttempt()); err != errProviderBusy {
		t.Errorf("one more sign-in = %v", err)
	}
}
