package accounts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/web"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

const invitationLife = 7 * 24 * time.Hour

// Invitations are email sent to strangers, so a company cannot send many.
var invitationsPerCompany = limit.Rule{Name: "invitations", Max: 50, Window: 24 * time.Hour}

type member struct{ ID, Name, Email, Role string }

// memberEvent is what webhooks say about a member.
type memberEvent struct {
	ID    string `json:"id"`
	Email string `json:"email"`
}

type invited struct{ ID, Email, Role string }

type companyView struct {
	Company     *auth.Tenant
	Members     []member
	Invitations []invited
	Problem     string
	DeleteAfter *time.Time
	// Billing is whether plans are sold here.
	Billing bool
}

// CanManage lets the template hide what the server would refuse anyway.
func (v companyView) CanManage() bool { return v.Company.Role.Includes(auth.Admin) }

// CanRead is for the pages that managers and support may open.
func (v companyView) CanRead() bool { return v.CanManage() || v.Company.Role == auth.Support }

// IsOwner is CanManage for what only an owner may do.
func (v companyView) IsOwner() bool { return v.Company.Role.Includes(auth.Owner) }

func (h handler) showCompany(w http.ResponseWriter, r *http.Request) {
	h.renderCompany(w, r, http.StatusOK, "")
}

func (h handler) renderCompany(w http.ResponseWriter, r *http.Request, status int, problem string) {
	v := companyView{Company: auth.From(r.Context()).Tenant, Problem: problem, Billing: h.seats != nil}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(r.Context(), `SELECT delete_after FROM accounts.tenants WHERE id = $1`, v.Company.ID).Scan(&v.DeleteAfter); err != nil {
			return err
		}
		rows, err := tx.Query(r.Context(), `
			SELECT u.id::text, u.name, u.email, m.role FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id
			WHERE m.tenant_id = $1 ORDER BY u.email LIMIT 500`, v.Company.ID)
		if err != nil {
			return err
		}
		if v.Members, err = pgx.CollectRows(rows, pgx.RowToStructByPos[member]); err != nil || !v.CanRead() {
			return err
		}
		rows, err = tx.Query(r.Context(), `
			SELECT id::text, email, role FROM accounts.invitations
			WHERE tenant_id = $1 AND expires_at > now() ORDER BY email LIMIT 500`, v.Company.ID)
		if err != nil {
			return err
		}
		v.Invitations, err = pgx.CollectRows(rows, pgx.RowToStructByPos[invited])
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	web.Render(w, r, status, h.company, v)
}

func (h handler) renameCompany(w http.ResponseWriter, r *http.Request) {
	name, ok := parseName(r.PostFormValue("name"))
	if !ok {
		h.renderCompany(w, r, http.StatusUnprocessableEntity, "Use 1 to 100 characters for the name.")
		return
	}
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		if _, err := tx.Exec(ctx, `UPDATE accounts.tenants SET name = $1 WHERE id = $2`, name, tenant.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "company.rename", "renamed the company to "+name)
	})
}

func (h handler) invite(w http.ResponseWriter, r *http.Request) {
	email, ok := parseEmail(r.PostFormValue("email"))
	role := auth.Role(r.PostFormValue("role"))
	if !ok || role != auth.Admin && role != auth.Member {
		h.renderCompany(w, r, http.StatusUnprocessableEntity, "Enter a complete email address and choose a role.")
		return
	}
	me := auth.From(r.Context())
	if allowed, err := h.Limits.Allow(r.Context(), invitationsPerCompany, me.Tenant.ID); err != nil {
		httpapi.Fail(w, r, err)
		return
	} else if !allowed {
		httpapi.TooMany(w, r, invitationsPerCompany)
		return
	}
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		var already bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id
			               WHERE m.tenant_id = $1 AND u.email = $2)`, tenant.ID, email).Scan(&already); err != nil {
			return err
		}
		if already {
			return problem(email + " is already a member.")
		}
		if err := h.checkSeats(ctx, tx, tenant.ID, email); err != nil {
			return err
		}
		expires := time.Now().Add(invitationLife)
		if _, err := tx.Exec(ctx, `
			INSERT INTO accounts.invitations (tenant_id, email, role, expires_at) VALUES ($1, $2, $3, $4)
			ON CONFLICT (tenant_id, email) DO UPDATE SET role = excluded.role, expires_at = excluded.expires_at`,
			tenant.ID, email, role, expires); err != nil {
			return err
		}
		if err := audit.Record(ctx, tx, "invitation.send", "invited "+email+" as "+string(role)); err != nil {
			return err
		}
		// The link carries no secret: only someone who can read this inbox can sign in with
		// the invited address.
		_, err := h.Queue.InsertTx(ctx, tx, mail.Job{
			To:      email,
			Subject: fmt.Sprintf("Join %s on %s", tenant.Name, web.Product),
			Text: fmt.Sprintf("%s invited you to join %s on %s.\n\nSign in with this email address to accept:\n%s/login\n\nThe invitation is open for 7 days.\n",
				me.Email, tenant.Name, web.Product, h.PublicURL),
			ExpiresAt: expires,
		}, nil)
		return err
	})
}

// SeatLimit returns how many people the company that tx acts for may have, or 0 for no limit.
type SeatLimit func(ctx context.Context, tx pgx.Tx) (int, error)

// checkSeats makes sure that one more invitation fits the company's plan. Nobody is put out
// when the plan shrinks: the company only cannot grow.
func (h handler) checkSeats(ctx context.Context, tx pgx.Tx, tenantID, email string) error {
	if h.seats == nil {
		return nil
	}
	limit, err := h.seats(ctx, tx)
	if err != nil || limit == 0 {
		return err
	}
	// Two invitations sent together take turns, or both would find the last seat free.
	if _, err := tx.Exec(ctx, `SELECT FROM accounts.tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
		return err
	}
	var taken int
	if err := tx.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM accounts.members WHERE tenant_id = $1)
		     + (SELECT count(*) FROM accounts.invitations WHERE tenant_id = $1 AND email <> $2 AND expires_at > now())`,
		tenantID, email).Scan(&taken); err != nil {
		return err
	}
	if taken >= limit {
		return problem(fmt.Sprintf("Your plan includes %d people, counting invitations. An owner can change it under Plan and billing.", limit))
	}
	return nil
}

func (h handler) cancelInvitation(w http.ResponseWriter, r *http.Request) {
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		var email string
		if err := tx.QueryRow(ctx, `DELETE FROM accounts.invitations WHERE id = $1 AND tenant_id = $2 RETURNING email`,
			r.PathValue("id"), tenant.ID).Scan(&email); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "invitation.cancel", "cancelled the invitation to "+email)
	})
}

func (h handler) changeRole(w http.ResponseWriter, r *http.Request) {
	role := auth.Role(r.PostFormValue("role"))
	if !role.Includes(auth.Member) {
		h.renderCompany(w, r, http.StatusUnprocessableEntity, "Choose a role.")
		return
	}
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		before, err := lockMember(ctx, tx, tenant.ID, r.PathValue("id"), role == auth.Owner)
		if err != nil || before.Role == string(role) {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts.members SET role = $1 WHERE tenant_id = $2 AND user_id = $3`,
			role, tenant.ID, before.ID); err != nil {
			return err
		}
		return audit.Record(ctx, tx, "member.role", fmt.Sprintf("changed %s from %s to %s", before.Email, before.Role, role))
	})
}

func (h handler) removeMember(w http.ResponseWriter, r *http.Request) {
	h.change(w, r, func(ctx context.Context, tx pgx.Tx, tenant *auth.Tenant) error {
		who, err := lockMember(ctx, tx, tenant.ID, r.PathValue("id"), false)
		if err != nil {
			return err
		}
		if who.Role != string(auth.Member) && tenant.Role != auth.Owner {
			return problem("Only an owner can remove an admin or an owner.")
		}
		if err := audit.Record(ctx, tx, "member.remove", "removed "+who.Email); err != nil {
			return err
		}
		if err := webhooks.Publish(ctx, tx, h.Queue, "member.leave", memberEvent{who.ID, who.Email}); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM accounts.members WHERE tenant_id = $1 AND user_id = $2`, tenant.ID, who.ID)
		return err
	})
}

func (h handler) leaveCompany(w http.ResponseWriter, r *http.Request) {
	me := auth.From(r.Context())
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		if _, err := lockMember(r.Context(), tx, me.Tenant.ID, me.UserID, false); err != nil {
			return err
		}
		if err := audit.Record(r.Context(), tx, "member.leave", "left"); err != nil {
			return err
		}
		if err := webhooks.Publish(r.Context(), tx, h.Queue, "member.leave", memberEvent{me.UserID, me.Email}); err != nil {
			return err
		}
		_, err := tx.Exec(r.Context(), `DELETE FROM accounts.members WHERE tenant_id = $1 AND user_id = $2`, me.Tenant.ID, me.UserID)
		return err
	})
	h.finish(w, r, err, "/")
}

// lockMember returns the member, and makes sure that the company keeps an owner.
// Changes to the members of one company take turns on its row: without that, two owners who
// leave together would each see the other still there.
func lockMember(ctx context.Context, tx pgx.Tx, tenantID, userID string, staysOwner bool) (m member, err error) {
	if !auth.IsUUID(userID) {
		return m, pgx.ErrNoRows
	}
	if _, err := tx.Exec(ctx, `SELECT FROM accounts.tenants WHERE id = $1 FOR UPDATE`, tenantID); err != nil {
		return m, err
	}
	var owners int
	if err := tx.QueryRow(ctx, `
		SELECT u.id::text, u.email, m.role, (SELECT count(*) FROM accounts.members WHERE tenant_id = $1 AND role = 'owner')
		FROM accounts.members m JOIN accounts.users u ON u.id = m.user_id
		WHERE m.tenant_id = $1 AND m.user_id = $2`, tenantID, userID).Scan(&m.ID, &m.Email, &m.Role, &owners); err != nil {
		return m, err
	}
	if m.Role == string(auth.Owner) && owners == 1 && !staysOwner {
		return m, problem("A company needs an owner. Make someone else an owner first.")
	}
	return m, nil
}

// problem is an error whose text is written for the person.
type problem string

func (p problem) Error() string { return string(p) }

func asProblem(err error) (string, bool) {
	p, ok := errors.AsType[problem](err)
	return string(p), ok
}

func (h handler) change(w http.ResponseWriter, r *http.Request, fn func(context.Context, pgx.Tx, *auth.Tenant) error) {
	if id := r.PathValue("id"); id != "" && !auth.IsUUID(id) {
		notFound(w, r)
		return
	}
	tenant := auth.From(r.Context()).Tenant
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error { return fn(r.Context(), tx, tenant) })
	h.finish(w, r, err, "/c/"+tenant.Slug)
}

func (h handler) finish(w http.ResponseWriter, r *http.Request, err error, next string) {
	if p, ok := asProblem(err); ok {
		h.renderCompany(w, r, http.StatusUnprocessableEntity, p)
		return
	}
	switch {
	case db.IsNoRows(err):
		notFound(w, r)
	case err != nil:
		httpapi.Fail(w, r, err)
	default:
		seeOther(w, r, next)
	}
}
