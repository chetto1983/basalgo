package accounts

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/web"
)

const (
	codeLife    = 10 * time.Minute
	codeTries   = 5
	sessionLife = 30 * 24 * time.Hour
)

// Someone who asks for codes for another person's address gets five guesses in a hundred
// million for each email sent, and few emails.
var (
	codesPerEmail   = limit.Rule{Name: "code-email", Max: 5, Window: 15 * time.Minute}
	codesPerAddress = limit.Rule{Name: "code-address", Max: 30, Window: 15 * time.Minute}
)

type signInView struct{ Email, Problem string }

func (h handler) showSignIn(w http.ResponseWriter, r *http.Request) {
	web.Render(w, r, http.StatusOK, h.signIn, signInView{})
}

func (h handler) sendCode(w http.ResponseWriter, r *http.Request) {
	email, ok := parseEmail(r.PostFormValue("email"))
	if !ok {
		web.Render(w, r, http.StatusUnprocessableEntity, h.signIn,
			signInView{Email: r.PostFormValue("email"), Problem: "Enter a complete email address, such as name@example.com."})
		return
	}
	for _, check := range []struct {
		rule limit.Rule
		key  string
	}{{codesPerAddress, httpapi.ClientAddress(r)}, {codesPerEmail, email}} {
		allowed, err := h.Limits.Allow(r.Context(), check.rule, check.key)
		if err != nil {
			// Unlike other traffic, sign-in stops: without limits, codes could be guessed.
			httpapi.Fail(w, r, err)
			return
		}
		if !allowed {
			httpapi.TooMany(w, r, check.rule)
			return
		}
	}

	n, err := rand.Int(rand.Reader, big.NewInt(1e8))
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	code := fmt.Sprintf("%08d", n)
	token, expires := newToken(), time.Now().Add(codeLife)
	err = pgx.BeginFunc(r.Context(), h.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `
			INSERT INTO accounts.sign_ins (token_hash, email, code_hash, expires_at) VALUES ($1, $2, $3, $4)`,
			hash(token), email, hash(token, code), expires); err != nil {
			return err
		}
		// The queue holds the code in clear until the job is cleaned up. It is of no use
		// without the token, which exists only in the browser.
		_, err := h.Queue.InsertTx(r.Context(), tx, mail.Job{
			To:      email,
			Subject: fmt.Sprintf("%s %s is your %s code", code[:4], code[4:], web.Product),
			Text: fmt.Sprintf("Enter this code to sign in to %s:\n\n%s %s\n\nIt works for 10 minutes, only in the browser where you asked for it.\nIf you did not ask for it, ignore this email and share the code with nobody.\n",
				web.Product, code[:4], code[4:]),
			ExpiresAt: expires,
		}, nil)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.cookies.set(w, "signin", token, codeLife)
	seeOther(w, r, "/login/code")
}

func (h handler) showCode(w http.ResponseWriter, r *http.Request) {
	if _, err := r.Cookie(h.cookies.name("signin")); err != nil {
		seeOther(w, r, "/login")
		return
	}
	web.Render(w, r, http.StatusOK, h.code, signInView{})
}

func (h handler) checkCode(w http.ResponseWriter, r *http.Request) {
	cookie, err := r.Cookie(h.cookies.name("signin"))
	if err != nil {
		seeOther(w, r, "/login")
		return
	}
	code := strings.Join(strings.Fields(r.PostFormValue("code")), "")

	// The try is counted, and committed, before the code is compared: parallel guesses
	// cannot share one.
	var email string
	var want []byte
	err = h.Pool.QueryRow(r.Context(), `
		UPDATE accounts.sign_ins SET attempts = attempts + 1
		WHERE token_hash = $1 AND expires_at > now() AND attempts < $2
		RETURNING email, code_hash`, hash(cookie.Value), codeTries).Scan(&email, &want)
	if errors.Is(err, pgx.ErrNoRows) {
		h.cookies.clear(w, "signin")
		web.Render(w, r, http.StatusUnprocessableEntity, h.signIn, signInView{Problem: "That code has expired. Ask for a new one."})
		return
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	if subtle.ConstantTimeCompare(hash(cookie.Value, code), want) != 1 {
		web.Render(w, r, http.StatusUnprocessableEntity, h.code, signInView{Problem: "That code is not right. Check the latest email."})
		return
	}

	token := newToken()
	err = pgx.BeginFunc(r.Context(), h.Pool, func(tx pgx.Tx) error {
		// Deleting the row is what uses the code, so it works once.
		if tag, err := tx.Exec(r.Context(), `DELETE FROM accounts.sign_ins WHERE token_hash = $1`, hash(cookie.Value)); err != nil {
			return err
		} else if tag.RowsAffected() == 0 {
			return errUsed
		}
		var userID string
		if err := tx.QueryRow(r.Context(), `SELECT accounts.person_for($1)::text`, email).Scan(&userID); err != nil {
			return err
		}
		if _, err := tx.Exec(r.Context(), `SELECT set_config('basalgo.user_id', $1, true)`, userID); err != nil {
			return err
		}
		_, err := tx.Exec(r.Context(), `
			INSERT INTO accounts.sessions (token_hash, user_id, device, expires_at) VALUES ($1, $2, $3, $4)`,
			hash(token), userID, device(r.UserAgent()), time.Now().Add(sessionLife))
		return err
	})
	if errors.Is(err, errUsed) {
		seeOther(w, r, "/login")
		return
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.cookies.clear(w, "signin")
	h.cookies.set(w, "session", token, sessionLife)
	seeOther(w, r, "/")
}

var errUsed = errors.New("code already used")

func (h handler) signOut(w http.ResponseWriter, r *http.Request) {
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), `DELETE FROM accounts.sessions WHERE id = $1`, auth.From(r.Context()).SessionID)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.cookies.clear(w, "session")
	seeOther(w, r, "/login")
}

// device turns a User-Agent into the few words a person recognises in the session list.
func device(agent string) string {
	find := func(options ...string) string {
		for _, o := range options {
			mark, label, _ := strings.Cut(o, "=")
			if strings.Contains(agent, mark) {
				return label
			}
		}
		return ""
	}
	// Order matters: Edge and Chrome also claim to be Safari, Android also says Linux.
	browser := find("Edg=Edge", "OPR=Opera", "Firefox=Firefox", "Chrome=Chrome", "Safari=Safari")
	system := find("Android=Android", "iPhone=iPhone", "iPad=iPad", "Windows=Windows", "Mac OS X=Mac", "Linux=Linux")
	switch {
	case browser != "" && system != "":
		return browser + " on " + system
	case browser+system != "":
		return browser + system
	}
	return "Unknown device"
}
