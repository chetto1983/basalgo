package accounts

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/web"
)

func (h handler) provider(r *http.Request) *provider {
	for _, p := range h.providers {
		if p.Name == r.PathValue("provider") {
			return p
		}
	}
	return nil
}

func (h handler) leaveForProvider(w http.ResponseWriter, r *http.Request) {
	p := h.provider(r)
	if p == nil {
		notFound(w, r)
		return
	}
	a := newAttempt()
	address, err := p.leave(r.Context(), a)
	if err != nil {
		h.providerFailed(w, r, p, err)
		return
	}
	h.cookies.set(w, "provider", a.String(), codeLife)
	http.Redirect(w, r, address, http.StatusSeeOther)
}

func (h handler) returnFromProvider(w http.ResponseWriter, r *http.Request) {
	p := h.provider(r)
	if p == nil {
		notFound(w, r)
		return
	}
	cookie, err := r.Cookie(h.cookies.name("provider"))
	if err != nil {
		h.signInProblem(w, r, "That sign-in has expired. Start again.")
		return
	}
	h.cookies.clear(w, "provider")
	a, ok := parseAttempt(cookie.Value)
	if !ok || !a.matches(r.FormValue("state")) {
		h.signInProblem(w, r, "That sign-in did not start in this browser. Start again.")
		return
	}
	if r.FormValue("error") != "" {
		slog.Info("provider refused", "provider", p.Name, "error", r.FormValue("error"))
		h.signInProblem(w, r, "The sign-in with "+p.Label+" was not completed.")
		return
	}
	said, err := p.claims(r.Context(), a, r.FormValue("code"))
	if err != nil {
		h.providerFailed(w, r, p, err)
		return
	}

	var userID string
	err = h.Pool.QueryRow(r.Context(), `SELECT coalesce(accounts.person_with($1, $2)::text, '')`, said.Issuer, said.Subject).Scan(&userID)
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	if userID == "" && !said.Verified {
		// Anyone can run a provider's tenant and write any address in it, so an address that
		// is not vouched for is proven with a code, once, before it opens an account.
		email, ok := parseEmail(said.Email)
		if !ok {
			h.signInProblem(w, r, p.Label+" did not share your email address. Sign in with a code instead.")
			return
		}
		h.startCode(w, r, email, &said.identity)
		return
	}
	email, ok := parseEmail(said.Email)
	if userID == "" && !ok {
		h.signInProblem(w, r, p.Label+" did not share your email address. Sign in with a code instead.")
		return
	}
	h.openSession(w, r, func(ctx context.Context, tx pgx.Tx) (string, error) {
		if userID != "" {
			return userID, nil
		}
		return h.enroll(ctx, tx, email, said.Name, &said.identity)
	})
}

// enroll finds or creates the person behind a proven address, and links the outside account.
// It leaves the transaction acting for that person.
func (h handler) enroll(ctx context.Context, tx pgx.Tx, email, name string, outside *identity) (string, error) {
	var userID string
	if err := tx.QueryRow(ctx, `SELECT accounts.person_for($1)::text`, email).Scan(&userID); err != nil {
		return "", err
	}
	if outside == nil {
		return userID, nil
	}
	if err := actAs(ctx, tx, userID); err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO accounts.identities (issuer, subject, user_id, provider) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
		outside.Issuer, outside.Subject, userID, outside.Provider); err != nil {
		return "", err
	}
	if name, ok := parseName(name); ok {
		if _, err := tx.Exec(ctx, `UPDATE accounts.users SET name = $1 WHERE id = $2 AND name = ''`, name, userID); err != nil {
			return "", err
		}
	}
	return userID, nil
}

func (h handler) unlink(w http.ResponseWriter, r *http.Request) {
	h.removeOwn(w, r, `DELETE FROM accounts.identities WHERE id = $1`)
}

// removeOwn deletes the row named in the path. Row-level security hides other people's.
func (h handler) removeOwn(w http.ResponseWriter, r *http.Request, statement string) {
	id := r.PathValue("id")
	if !auth.IsUUID(id) {
		notFound(w, r)
		return
	}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), statement, id)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	seeOther(w, r, "/account")
}

func (h handler) providerFailed(w http.ResponseWriter, r *http.Request, p *provider, err error) {
	if errors.Is(err, context.Canceled) {
		return // the person left
	}
	slog.Error("sign-in with a provider", "provider", p.Name, "error", err)
	h.signInProblem(w, r, "Signing in with "+p.Label+" is not working right now. Use a code instead.")
}

func (h handler) signInProblem(w http.ResponseWriter, r *http.Request, problem string) {
	web.Render(w, r, http.StatusUnprocessableEntity, h.signIn, h.signInView("", problem))
}
