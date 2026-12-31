package accounts

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/config"
)

// providerTimeout is shorter than a request's deadline, so that a slow provider still gets a
// readable answer. busyProviders keeps one from filling every slot of the API.
const (
	providerTimeout = 3 * time.Second
	busyProviders   = 16
)

var errProviderBusy = errors.New("too many sign-ins are waiting for providers")

// identity is an account at a provider.
type identity struct {
	Issuer, Subject, Provider string
}

// claims is what a provider says about the person. Verified means that it vouches for Email.
type claims struct {
	identity
	Email, Name string
	Verified    bool
}

// provider signs people in with OpenID Connect: Google, Microsoft, Zitadel, Keycloak, Okta.
type provider struct {
	config.OIDCProvider
	redirectURL string
	client      *http.Client
	busy        chan struct{}

	mu         sync.Mutex
	discovered *oidc.Provider
}

func newProvider(c config.OIDCProvider, publicURL string) *provider {
	return &provider{
		OIDCProvider: c, redirectURL: publicURL + "/login/with/" + c.Name + "/callback",
		client: &http.Client{Timeout: providerTimeout}, busy: make(chan struct{}, busyProviders),
	}
}

// microsoftTenant is the issuer Microsoft declares for applications open to every company.
// The token names the real one. Source: learn.microsoft.com/entra/identity-platform/access-tokens
const microsoftTenant = "https://login.microsoftonline.com/{tenantid}/v2.0"

func (p *provider) manyTenants() bool {
	return p.Issuer == "https://login.microsoftonline.com/common/v2.0" ||
		p.Issuer == "https://login.microsoftonline.com/organizations/v2.0"
}

// discover reads the provider's addresses once, at the first use: a provider that is down
// must not stop the API from starting.
func (p *provider) discover(ctx context.Context) (*oidc.Provider, error) {
	p.mu.Lock()
	found := p.discovered
	p.mu.Unlock()
	if found != nil {
		return found, nil
	}
	if p.manyTenants() {
		ctx = oidc.InsecureIssuerURLContext(ctx, microsoftTenant) // checked in verify
	}
	found, err := oidc.NewProvider(ctx, p.Issuer)
	if err != nil {
		return nil, fmt.Errorf("discover %s: %w", p.Name, err)
	}
	p.mu.Lock()
	p.discovered = found
	p.mu.Unlock()
	return found, nil
}

func (p *provider) enter(ctx context.Context) (context.Context, func(), error) {
	select {
	case p.busy <- struct{}{}:
		return oidc.ClientContext(ctx, p.client), func() { <-p.busy }, nil
	default:
		return nil, nil, errProviderBusy
	}
}

func (p *provider) oauth(found *oidc.Provider) *oauth2.Config {
	return &oauth2.Config{
		ClientID: p.ClientID, ClientSecret: p.ClientSecret, RedirectURL: p.redirectURL,
		Endpoint: found.Endpoint(), Scopes: []string{oidc.ScopeOpenID, "email", "profile"},
	}
}

// attempt ties the answer of a provider to the browser that left for it.
type attempt struct{ state, nonce, verifier string }

func newAttempt() attempt {
	return attempt{state: newToken(), nonce: newToken(), verifier: oauth2.GenerateVerifier()}
}

func (a attempt) String() string { return a.state + "." + a.nonce + "." + a.verifier }

func parseAttempt(cookie string) (attempt, bool) {
	parts := strings.Split(cookie, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" {
		return attempt{}, false
	}
	return attempt{parts[0], parts[1], parts[2]}, true
}

func (a attempt) matches(state string) bool {
	return subtle.ConstantTimeCompare([]byte(a.state), []byte(state)) == 1
}

// leave returns the address at the provider where the person signs in.
func (p *provider) leave(ctx context.Context, a attempt) (string, error) {
	ctx, done, err := p.enter(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	found, err := p.discover(ctx)
	if err != nil {
		return "", err
	}
	return p.oauth(found).AuthCodeURL(a.state, oidc.Nonce(a.nonce), oauth2.S256ChallengeOption(a.verifier)), nil
}

// claims exchanges the code the browser came back with for a verified statement.
func (p *provider) claims(ctx context.Context, a attempt, code string) (claims, error) {
	ctx, done, err := p.enter(ctx)
	if err != nil {
		return claims{}, err
	}
	defer done()
	found, err := p.discover(ctx)
	if err != nil {
		return claims{}, err
	}
	tokens, err := p.oauth(found).Exchange(ctx, code, oauth2.VerifierOption(a.verifier))
	if err != nil {
		return claims{}, fmt.Errorf("exchange the code: %w", err)
	}
	raw, _ := tokens.Extra("id_token").(string)
	verified, err := found.VerifierContext(ctx, &oidc.Config{ClientID: p.ClientID, SkipIssuerCheck: p.manyTenants()}).Verify(ctx, raw)
	if err != nil {
		return claims{}, fmt.Errorf("id token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(verified.Nonce), []byte(a.nonce)) != 1 {
		return claims{}, errors.New("id token: it answers another sign-in")
	}
	var said struct {
		Email    string `json:"email"`
		Name     string `json:"name"`
		TenantID string `json:"tid"`
		// Some providers send "true" as text. Anything but a plain true counts as unproven.
		EmailVerified any `json:"email_verified"`
	}
	if err := verified.Claims(&said); err != nil {
		return claims{}, fmt.Errorf("id token: %w", err)
	}
	if p.manyTenants() &&
		(!auth.IsUUID(said.TenantID) || verified.Issuer != strings.Replace(microsoftTenant, "{tenantid}", said.TenantID, 1)) {
		return claims{}, errors.New("id token: the issuer is not the tenant it names")
	}
	if verified.Subject == "" {
		return claims{}, errors.New("id token: no subject")
	}
	return claims{
		Issuer: verified.Issuer, Subject: verified.Subject, Provider: p.Label,
		Email: said.Email, Name: said.Name, Verified: said.EmailVerified == true,
	}, nil
}
