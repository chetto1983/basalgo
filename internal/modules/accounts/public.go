package accounts

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
)

// The names in the public API. Changing one breaks programs that we do not control.
type (
	publicCompany struct {
		Slug      string    `json:"slug"`
		Name      string    `json:"name"`
		CreatedAt time.Time `json:"created_at"`
	}
	publicMember struct {
		ID    string    `json:"id"`
		Email string    `json:"email"`
		Name  string    `json:"name"`
		Role  string    `json:"role"`
		Since time.Time `json:"since"`
	}
)

func (h handler) getCompany(w http.ResponseWriter, r *http.Request) {
	tenant := auth.From(r.Context()).Tenant
	c := publicCompany{Slug: tenant.Slug, Name: tenant.Name}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		return tx.QueryRow(r.Context(), `SELECT created_at FROM accounts.tenants WHERE id = $1`, tenant.ID).Scan(&c.CreatedAt)
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	httpapi.WriteJSON(w, http.StatusOK, c)
}

const membersPage = 100

// listMembers returns the members by ID, a page at a time: after is the last ID already seen.
func (h handler) listMembers(w http.ResponseWriter, r *http.Request) {
	after := r.URL.Query().Get("after")
	if after == "" {
		after = "00000000-0000-0000-0000-000000000000"
	} else if !auth.IsUUID(after) {
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_after", "after must be the value of next from the previous page.")
		return
	}
	page := struct {
		Members []publicMember `json:"members"`
		Next    *string        `json:"next"`
	}{}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(r.Context(), `
			SELECT u.id::text, u.email, u.name, m.role, m.created_at FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id
			WHERE m.tenant_id = $1 AND m.user_id > $2 ORDER BY m.user_id LIMIT $3`, auth.From(r.Context()).Tenant.ID, after, membersPage+1)
		if err != nil {
			return err
		}
		page.Members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[publicMember])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	if len(page.Members) > membersPage {
		page.Members = page.Members[:membersPage]
		page.Next = &page.Members[membersPage-1].ID
	}
	httpapi.WriteJSON(w, http.StatusOK, page)
}
