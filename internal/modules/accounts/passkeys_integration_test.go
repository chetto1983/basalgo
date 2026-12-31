//go:build integration

package accounts_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/descope/virtualwebauthn"

	"github.com/chetto1983/basalgo/internal/apitest"
)

var here = virtualwebauthn.RelyingParty{ID: "localhost", Name: "Basalgo", Origin: apitest.PublicURL}

// phone holds one passkey, as a person's device does.
type phone struct {
	authenticator virtualwebauthn.Authenticator
	credential    virtualwebauthn.Credential
}

func newPhone() *phone {
	return &phone{virtualwebauthn.NewAuthenticator(), virtualwebauthn.NewCredential(virtualwebauthn.KeyTypeEC2)}
}

// create answers a request for a new passkey.
func (p *phone) create(t *testing.T, b *apitest.Browser, site virtualwebauthn.RelyingParty) string {
	t.Helper()
	asked := b.Post("/account/passkeys/options")
	options, err := virtualwebauthn.ParseAttestationOptions(asked.Body.String())
	if err != nil {
		t.Fatalf("options = %d %s: %v", asked.Code, asked.Body, err)
	}
	p.authenticator.Options.UserHandle = []byte(options.UserID)
	return virtualwebauthn.CreateAttestationResponse(site, p.authenticator, p.credential, *options)
}

// answer signs what the sign-in page asks.
func (p *phone) answer(t *testing.T, b *apitest.Browser, site virtualwebauthn.RelyingParty) string {
	t.Helper()
	asked := b.Post("/login/passkey/options")
	options, err := virtualwebauthn.ParseAssertionOptions(asked.Body.String())
	if err != nil {
		t.Fatalf("options = %d %s: %v", asked.Code, asked.Body, err)
	}
	p.credential.Counter++
	return virtualwebauthn.CreateAssertionResponse(site, p.authenticator, p.credential, *options)
}

// withPasskey signs email in and adds a passkey to the account.
func (s stack) withPasskey(email string) (*apitest.Browser, *phone) {
	s.t.Helper()
	b, p := s.signIn(email), newPhone()
	if rec := b.Post("/account/passkeys", "answer", p.create(s.t, b, here)); rec.Code != http.StatusSeeOther {
		s.t.Fatalf("add a passkey = %d %s", rec.Code, rec.Body)
	}
	return b, p
}

func refusedPasskey(t *testing.T, why string, b *apitest.Browser, answer string) {
	t.Helper()
	rec := b.Post("/login/passkey", "answer", answer)
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Email me a code") || b.Cookies["session"] != "" {
		t.Errorf("%s = %d %s", why, rec.Code, rec.Body)
	}
}

func TestPasskeySignsIn(t *testing.T) {
	s := newStack(t)
	first, p := s.withPasskey("anna@example.com")
	if n := s.text(`SELECT count(*)::text FROM river.river_job WHERE args->>'to' = 'anna@example.com' AND args->>'subject' LIKE 'A passkey was added%'`); n != "1" {
		t.Errorf("%s emails about the new passkey, want 1", n)
	}
	for range 2 {
		b := apitest.NewBrowser(s.api)
		if rec := b.Post("/login/passkey", "answer", p.answer(t, b, here)); rec.Code != http.StatusSeeOther {
			t.Fatalf("sign in = %d %s", rec.Code, rec.Body)
		}
		if page := b.Get("/account").Body.String(); !strings.Contains(page, "anna@example.com") || !strings.Contains(page, "last used") {
			t.Errorf("signed in as someone else, or the use was not noted: %s", page)
		}
	}

	path := "/account/passkeys/" + s.text(`SELECT id::text FROM accounts.passkeys`) + "/remove"
	s.signIn("bruno@example.com").Post(path)
	b := apitest.NewBrowser(s.api)
	if b.Post("/login/passkey", "answer", p.answer(t, b, here)); b.Cookies["session"] == "" {
		t.Error("someone else removed the passkey")
	}
	first.Post(path)
	b = apitest.NewBrowser(s.api)
	refusedPasskey(t, "a removed passkey", b, p.answer(t, b, here))
}

func TestWrongPasskeyAnswersAreRefused(t *testing.T) {
	s := newStack(t)
	_, p := s.withPasskey("anna@example.com")
	b := apitest.NewBrowser(s.api)

	// Another site relays the challenge and gets the person to sign it there.
	elsewhere := here
	elsewhere.Origin = "https://basalgo.example.net"
	refusedPasskey(t, "an answer made on another site", b, p.answer(t, b, elsewhere))

	unverified := *p
	unverified.authenticator.Options.UserNotVerified = true
	refusedPasskey(t, "an answer without fingerprint or PIN", b, unverified.answer(t, b, here))

	stranger := newPhone()
	refusedPasskey(t, "an unknown passkey", b, stranger.answer(t, b, here))

	forged := newPhone()
	forged.credential.ID = p.credential.ID
	forged.authenticator.Options.UserHandle = p.authenticator.Options.UserHandle
	refusedPasskey(t, "a known passkey signed with another key", b, forged.answer(t, b, here))

	bruno := *p
	bruno.authenticator.Options.UserHandle = make([]byte, 16)
	refusedPasskey(t, "a passkey that names someone else", b, bruno.answer(t, b, here))

	refusedPasskey(t, "no answer", b, "")

	// The answer belongs to the browser that asked, and works once.
	answer := p.answer(t, b, here)
	refusedPasskey(t, "an answer in another browser", apitest.NewBrowser(s.api), answer)
	challenge := b.Cookies["passkey"]
	if rec := b.Post("/login/passkey", "answer", answer); rec.Code != http.StatusSeeOther {
		t.Fatalf("the right answer = %d %s", rec.Code, rec.Body)
	}
	replay := apitest.NewBrowser(s.api)
	replay.Cookies["passkey"] = challenge
	refusedPasskey(t, "an answer used twice", replay, answer)

	p.credential.Counter = 0
	refusedPasskey(t, "a copied passkey", replay, p.answer(t, replay, here))
}

func TestWrongNewPasskeysAreRefused(t *testing.T) {
	s := newStack(t)
	anna, p := s.withPasskey("anna@example.com")
	if options := anna.Post("/account/passkeys/options").Body.String(); !strings.Contains(options, "excludeCredentials") {
		t.Error("the device is not told about the passkey it has")
	}
	elsewhere := here
	elsewhere.Origin = "https://basalgo.example.net"
	bruno := s.signIn("bruno@example.com")
	for why, answer := range map[string]func() string{
		"made on another site": func() string { return newPhone().create(t, anna, elsewhere) },
		"for someone else": func() string {
			anna.Post("/account/passkeys/options")
			return newPhone().create(t, bruno, here)
		},
		"made of nothing": func() string {
			anna.Post("/account/passkeys/options")
			return "{}"
		},
	} {
		if rec := anna.Post("/account/passkeys", "answer", answer()); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("a passkey %s = %d", why, rec.Code)
		}
	}
	if rec := bruno.Post("/account/passkeys", "answer", p.create(t, bruno, here)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a passkey that already belongs to someone = %d", rec.Code)
	}
	if n := s.text(`SELECT count(*)::text FROM accounts.passkeys`); n != "1" {
		t.Errorf("%s passkeys, want 1", n)
	}
}
