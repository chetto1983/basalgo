package accounts

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/web"
)

type session struct {
	ID, Device string
	CreatedAt  time.Time
}

type linked struct{ ID, Provider string }

type passkey struct {
	ID, Device string
	CreatedAt  time.Time
	UsedAt     *time.Time
}

type accountView struct {
	Name, Problem string
	Script        string
	Passkeys      []passkey
	Linked        []linked
	Sessions      []session
}

func (h handler) showAccount(w http.ResponseWriter, r *http.Request) {
	h.renderAccount(w, r, http.StatusOK, accountView{Name: auth.From(r.Context()).Name})
}

func (h handler) renderAccount(w http.ResponseWriter, r *http.Request, status int, v accountView) {
	v.Script = passkeyScript.Path
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(r.Context(), `
			SELECT id::text, device, created_at FROM accounts.sessions
			WHERE expires_at > now() ORDER BY created_at DESC LIMIT 50`)
		if err != nil {
			return err
		}
		if v.Sessions, err = pgx.CollectRows(rows, pgx.RowToStructByPos[session]); err != nil {
			return err
		}
		rows, err = tx.Query(r.Context(), `SELECT id::text, device, created_at, used_at FROM accounts.passkeys ORDER BY created_at LIMIT 50`)
		if err != nil {
			return err
		}
		if v.Passkeys, err = pgx.CollectRows(rows, pgx.RowToStructByPos[passkey]); err != nil {
			return err
		}
		rows, err = tx.Query(r.Context(), `SELECT id::text, provider FROM accounts.identities ORDER BY created_at LIMIT 50`)
		if err != nil {
			return err
		}
		v.Linked, err = pgx.CollectRows(rows, pgx.RowToStructByPos[linked])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.account, v)
}

func (h handler) rename(w http.ResponseWriter, r *http.Request) {
	name, ok := parseName(r.PostFormValue("name"))
	if !ok {
		h.renderAccount(w, r, http.StatusUnprocessableEntity, accountView{Name: name, Problem: "Use 1 to 100 characters."})
		return
	}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), `UPDATE accounts.users SET name = $1 WHERE id = $2`, name, auth.From(r.Context()).UserID)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	seeOther(w, r, "/account")
}

func (h handler) signOutOthers(w http.ResponseWriter, r *http.Request) {
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(r.Context(), `DELETE FROM accounts.sessions WHERE id <> $1`, auth.From(r.Context()).SessionID)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	seeOther(w, r, "/account")
}
