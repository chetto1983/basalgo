// Package accounts signs people in, with a passkey, a code sent by email or an outside account, and
// manages companies, their members and invitations. There are no passwords to store, leak or hash.
package accounts

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"errors"
	"html/template"
	"io/fs"
	"net/http"
	"net/mail"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/web"
)

//go:embed migrations pages
var files embed.FS

func sub(dir string) fs.FS {
	f, err := fs.Sub(files, dir)
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return f
}

// Module returns the feature. People can also sign in with the given providers. Without a
// SeatLimit companies grow as they like.
func Module(providers []config.OIDCProvider, seats SeatLimit) module.Module {
	return module.Module{
		Name:       "accounts",
		Migrations: sub("migrations"),
		Routes:     func(d module.Deps) []httpapi.Route { return routes(d, providers, seats) },
		Jobs: func(workers *river.Workers, pool *pgxpool.Pool) {
			river.AddWorker(workers, &cleaner{pool: pool})
		},
		// On start too: the hour begins again whenever the worker restarts.
		Periodic: []*river.PeriodicJob{river.NewPeriodicJob(river.PeriodicInterval(time.Hour),
			func() (river.JobArgs, *river.InsertOpts) { return cleanArgs{}, nil },
			&river.PeriodicJobOpts{RunOnStart: true})},
	}
}

type handler struct {
	module.Deps
	cookies                                        cookies
	providers                                      []*provider
	passkeys                                       *webauthn.WebAuthn
	seats                                          SeatLimit
	signIn, code, home, account, company, activity *template.Template
}

func routes(d module.Deps, providers []config.OIDCProvider, seats SeatLimit) []httpapi.Route {
	pages := sub("pages")
	h := handler{
		Deps: d, cookies: cookiesFor(d.PublicURL), passkeys: newPasskeys(d.PublicURL), seats: seats,
		signIn: web.Page(pages, "sign_in.html"), code: web.Page(pages, "code.html"),
		home: web.Page(pages, "home.html"), account: web.Page(pages, "account.html"), activity: web.Page(pages, "activity.html"),
		company: web.Page(pages, "company.html"),
	}
	for _, p := range providers {
		h.providers = append(h.providers, newProvider(p, d.PublicURL))
	}
	return []httpapi.Route{
		{Pattern: "GET /login", Access: httpapi.Public, Handler: h.showSignIn},
		{Pattern: "POST /login", Access: httpapi.Public, Handler: h.sendCode},
		{Pattern: "GET /login/code", Access: httpapi.Public, Handler: h.showCode},
		{Pattern: "POST /login/code", Access: httpapi.Public, Handler: h.checkCode},
		{Pattern: "GET /login/with/{provider}", Access: httpapi.Public, Handler: h.leaveForProvider},
		{Pattern: "GET /login/with/{provider}/callback", Access: httpapi.Public, Handler: h.returnFromProvider},
		{Pattern: "POST /login/passkey/options", Access: httpapi.Public, Handler: h.askPasskey},
		{Pattern: "POST /login/passkey", Access: httpapi.Public, Handler: h.signInWithPasskey},
		{Pattern: "GET " + passkeyScript.Path, Access: httpapi.Public, Handler: passkeyScript.ServeHTTP},
		{Pattern: "POST /logout", Access: httpapi.SignedIn, Handler: h.signOut},

		{Pattern: "GET /{$}", Access: httpapi.SignedIn, Handler: h.showHome},
		{Pattern: "GET /account", Access: httpapi.SignedIn, Handler: h.showAccount},
		{Pattern: "POST /account", Access: httpapi.SignedIn, Handler: h.rename},
		{Pattern: "POST /account/sign-out-others", Access: httpapi.SignedIn, Handler: h.signOutOthers},
		{Pattern: "POST /account/passkeys/options", Access: httpapi.SignedIn, Handler: h.askNewPasskey},
		{Pattern: "POST /account/passkeys", Access: httpapi.SignedIn, Handler: h.addPasskey},
		{Pattern: "POST /account/passkeys/{id}/remove", Access: httpapi.SignedIn, Handler: h.removePasskey},
		{Pattern: "POST /account/linked/{id}/remove", Access: httpapi.SignedIn, Handler: h.unlink},
		{Pattern: "POST /companies", Access: httpapi.SignedIn, Handler: h.createCompany},
		{Pattern: "POST /invitations/{id}/accept", Access: httpapi.SignedIn, Handler: h.acceptInvitation},
		{Pattern: "POST /invitations/{id}/decline", Access: httpapi.SignedIn, Handler: h.declineInvitation},

		{Pattern: "GET /c/{company}", Access: httpapi.Member, Handler: h.showCompany},
		{Pattern: "GET /c/{company}/activity", Access: httpapi.Admin, Handler: h.showActivity},
		{Pattern: "POST /c/{company}/leave", Access: httpapi.Member, Handler: h.leaveCompany},
		{Pattern: "POST /c/{company}/name", Access: httpapi.Admin, Handler: h.renameCompany},
		{Pattern: "POST /c/{company}/invitations", Access: httpapi.Admin, Handler: h.invite},
		{Pattern: "POST /c/{company}/invitations/{id}/cancel", Access: httpapi.Admin, Handler: h.cancelInvitation},
		{Pattern: "POST /c/{company}/members/{id}/remove", Access: httpapi.Admin, Handler: h.removeMember},
		{Pattern: "POST /c/{company}/members/{id}/role", Access: httpapi.Owner, Handler: h.changeRole},
	}
}

// Sessions resolves session tokens for the HTTP layer.
type Sessions struct{ Pool *pgxpool.Pool }

// Authenticate implements httpapi.Authenticator.
func (s Sessions) Authenticate(ctx context.Context, token, slug string) (*auth.Principal, error) {
	if len(token) != tokenLength {
		return nil, nil
	}
	var p auth.Principal
	var tenantID, tenantSlug, tenantName, role *string
	err := s.Pool.QueryRow(ctx, `
		SELECT session_id::text, user_id::text, email, name, tenant_id::text, tenant_slug, tenant_name, role
		FROM accounts.authenticate($1, $2)`, hash(token), slug).
		Scan(&p.SessionID, &p.UserID, &p.Email, &p.Name, &tenantID, &tenantSlug, &tenantName, &role)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if tenantID != nil {
		p.Tenant = &auth.Tenant{ID: *tenantID, Slug: *tenantSlug, Name: *tenantName, Role: auth.Role(*role)}
	}
	return &p, nil
}

const tokenLength = 26 // rand.Text: 130 bits

func newToken() string { return rand.Text() }

func hash(parts ...string) []byte {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return sum[:]
}

type cookies struct {
	secure bool
}

func cookiesFor(publicURL string) cookies {
	return cookies{secure: strings.HasPrefix(publicURL, "https://")}
}

// SessionCookie is the cookie's name. Over HTTPS the __Host- prefix makes browsers refuse a
// cookie of that name set by another subdomain or over plain HTTP.
func SessionCookie(publicURL string) string { return cookiesFor(publicURL).name("session") }

func (c cookies) name(base string) string {
	if c.secure {
		return "__Host-" + base
	}
	return base
}

func (c cookies) set(w http.ResponseWriter, base, value string, life time.Duration) {
	http.SetCookie(w, &http.Cookie{ //nolint:gosec // Secure is off only on http://localhost
		Name: c.name(base), Value: value, Path: "/", MaxAge: int(life.Seconds()),
		HttpOnly: true, Secure: c.secure, SameSite: http.SameSiteLaxMode,
	})
}

func (c cookies) clear(w http.ResponseWriter, base string) { c.set(w, base, "", -time.Second) }

// parseEmail returns the address in the one form it is stored in.
func parseEmail(raw string) (string, bool) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	parsed, err := mail.ParseAddress(raw)
	if err != nil || parsed.Address != raw || len(raw) > 254 {
		return "", false
	}
	_, domain, _ := strings.Cut(raw, "@")
	return raw, strings.Contains(domain, ".")
}

// parseName accepts one line of text for people and companies.
func parseName(raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(name)
	return name, n >= 1 && n <= 100 && utf8.ValidString(name) && !strings.ContainsFunc(name, unicode.IsControl)
}

func seeOther(w http.ResponseWriter, r *http.Request, path string) {
	http.Redirect(w, r, path, http.StatusSeeOther)
}

func notFound(w http.ResponseWriter, r *http.Request) {
	httpapi.WriteError(w, r, http.StatusNotFound, "not_found", "This no longer exists.")
}

type cleanArgs struct{}

func (cleanArgs) Kind() string { return "accounts.delete_expired" }

type cleaner struct {
	river.WorkerDefaults[cleanArgs]
	pool *pgxpool.Pool
}

func (c *cleaner) Work(ctx context.Context, _ *river.Job[cleanArgs]) error {
	_, err := c.pool.Exec(ctx, `SELECT accounts.delete_expired()`)
	return err
}
