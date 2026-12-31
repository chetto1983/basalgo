//go:build integration

package accounts_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/modules/accounts"
	"github.com/chetto1983/basalgo/internal/oidctest"
)

func newStackWith(t *testing.T, fake *oidctest.Provider) stack {
	t.Helper()
	s := newStack(t)
	s.api = apitest.New(t, s.app, accounts.Sessions{Pool: s.app}, apitest.Unlimited{}, accounts.Module(accounts.Options{Providers: []config.OIDCProvider{{
		Name: "test", Label: "Test ID", Issuer: fake.URL, ClientID: oidctest.ClientID, ClientSecret: oidctest.ClientSecret,
	}}}))
	return s
}

// signInWith returns where the browser ends after the provider sent it back.
func signInWith(b *apitest.Browser, fake *oidctest.Provider) string {
	away := b.Get("/login/with/test")
	return b.Get("/login/with/test/callback?" + fake.Approve(away.Header().Get("Location"))).Header().Get("Location")
}

func says(subject, email string, verified bool) map[string]any {
	return map[string]any{"sub": subject, "email": email, "email_verified": verified, "name": "Anna Rossi"}
}

func TestVerifiedAddressSignsInAtOnce(t *testing.T) {
	fake := oidctest.New(t)
	s := newStackWith(t, fake)
	s.signIn("anna@example.com")
	annaID := s.userID("anna@example.com")

	fake.Claims = says("1", "Anna@Example.com", true)
	b := apitest.NewBrowser(s.api)
	if next := signInWith(b, fake); next != "/" || b.Get("/").Code != 200 {
		t.Fatalf("sign-in ended at %q", next)
	}
	if got := s.text(`SELECT user_id || ' ' || (SELECT name FROM accounts.users WHERE id = user_id) FROM accounts.identities`); got != annaID+" Anna Rossi" {
		t.Errorf("linked to %s, want the person who has that address", got)
	}

	// Afterwards the account is recognised by its subject, whatever address it reports.
	fake.Claims = says("1", "bruno@example.com", true)
	if signInWith(b, fake); !strings.Contains(b.Get("/account").Body.String(), "anna@example.com") {
		t.Error("a changed address changed the person")
	}
	// And another account that reports no address gets nothing.
	fake.Claims = map[string]any{"sub": "2"}
	stranger := apitest.NewBrowser(s.api)
	if signInWith(stranger, fake); stranger.Get("/").Code != http.StatusSeeOther {
		t.Error("an account without an address signed in")
	}
}

// Whoever runs a tenant at a provider can write the victim's address in it.
func TestUnverifiedAddressNeedsTheCode(t *testing.T) {
	fake := oidctest.New(t)
	s := newStackWith(t, fake)
	s.signIn("anna@example.com")

	fake.Claims = says("evil", "anna@example.com", false)
	b := apitest.NewBrowser(s.api)
	if next := signInWith(b, fake); next != "/login/code" || b.Get("/").Code != http.StatusSeeOther {
		t.Fatalf("an unproven address ended at %q", next)
	}
	b.Post("/login/code", "code", "00000000x")
	if n := s.text(`SELECT count(*)::text FROM accounts.identities`); n != "0" {
		t.Fatal("linked without the code")
	}
	b.Post("/login/code", "code", apitest.Code(t, s.app, "anna@example.com"))
	if b.Get("/").Code != http.StatusOK {
		t.Fatal("the right code did not sign in")
	}
	// Proven once, the next sign-in needs no code.
	again := apitest.NewBrowser(s.api)
	if next := signInWith(again, fake); next != "/" {
		t.Errorf("second sign-in ended at %q", next)
	}
}

func TestCallbackBelongsToOneBrowser(t *testing.T) {
	fake := oidctest.New(t)
	s := newStackWith(t, fake)
	fake.Claims = says("1", "anna@example.com", true)
	attacker := apitest.NewBrowser(s.api)
	query := fake.Approve(attacker.Get("/login/with/test").Header().Get("Location"))

	victim := apitest.NewBrowser(s.api)
	victim.Get("/login/with/test/callback?" + query)
	victim.Get("/login/with/test")
	victim.Get("/login/with/test/callback?" + query)
	if victim.Cookies["session"] != "" {
		t.Error("a link made by someone else signed the victim in")
	}
	if attacker.Get("/login/with/test/callback?" + query); attacker.Cookies["session"] == "" {
		t.Error("the browser that started was refused, so the check above proves nothing")
	}
	if rec := victim.Get("/login/with/nobody"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown provider = %d", rec.Code)
	}
}

func TestBrokenProviderLeavesTheCode(t *testing.T) {
	fake := oidctest.New(t)
	s := newStackWith(t, fake)
	fake.Close()
	rec := apitest.NewBrowser(s.api).Get("/login/with/test")
	if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Email me a code") {
		t.Errorf("provider down = %d %s", rec.Code, rec.Body)
	}
}

func TestUnlink(t *testing.T) {
	fake := oidctest.New(t)
	s := newStackWith(t, fake)
	fake.Claims = says("1", "anna@example.com", true)
	anna, bruno := apitest.NewBrowser(s.api), s.signIn("bruno@example.com")
	signInWith(anna, fake)
	path := "/account/linked/" + s.text(`SELECT id::text FROM accounts.identities`) + "/remove"
	bruno.Post(path)
	if n := s.text(`SELECT count(*)::text FROM accounts.identities`); n != "1" {
		t.Error("someone else removed the link")
	}
	if !strings.Contains(anna.Get("/account").Body.String(), "Test ID") {
		t.Error("the account page does not show the link")
	}
	anna.Post(path)
	if n := s.text(`SELECT count(*)::text FROM accounts.identities`); n != "0" {
		t.Error("the link is still there")
	}
}
