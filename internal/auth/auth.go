// Package auth says who is asking and for which tenant. The HTTP layer establishes both
// before a handler runs, and the database sees them on every transaction opened by InTx.
package auth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Role is a person's place in a tenant.
type Role string

// The roles, from the most to the least powerful.
const (
	Owner  Role = "owner"
	Admin  Role = "admin"
	Member Role = "member"
	// Support is an operator who looks into the company for a while. It includes no other
	// role: the HTTP layer lets it read, and its transactions cannot write.
	Support Role = "support"
)

// Includes reports whether r may do what needs role other.
func (r Role) Includes(other Role) bool {
	rank := map[Role]int{Member: 1, Admin: 2, Owner: 3}
	return rank[other] > 0 && rank[r] >= rank[other]
}

// Tenant is a company, and the asker's role in it.
type Tenant struct {
	ID, Slug, Name string
	Role           Role
}

// Principal is a signed-in person, or a program with an API key. Tenant is set only on routes
// that name one.
type Principal struct {
	SessionID, UserID, Email, Name string
	// KeyID is set for a program, which has no UserID.
	KeyID string
	// Operator is one of those who run the product.
	Operator bool
	Tenant   *Tenant
}

type key struct{}

// With returns a context that carries p.
func With(ctx context.Context, p *Principal) context.Context {
	return context.WithValue(ctx, key{}, p)
}

// From returns the principal the HTTP layer established, or nil on a public route.
func From(ctx context.Context) *Principal {
	p, _ := ctx.Value(key{}).(*Principal)
	return p
}

// InTx runs fn in a transaction limited by row-level security to the context's person and
// tenant.
func InTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	p := From(ctx)
	if p == nil {
		return errors.New("auth: no principal in context")
	}
	scope := Scope{UserID: p.UserID}
	if p.Tenant != nil {
		scope.TenantID = p.Tenant.ID
		scope.readOnly = p.Tenant.Role == Support
	}
	return scope.InTx(ctx, pool, fn)
}

// Scope names whom a transaction acts for, where there is no request: jobs and sign-in.
type Scope struct {
	UserID, TenantID string
	readOnly         bool
}

var uuid = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// IsUUID reports whether s is a lower-case UUID.
func IsUUID(s string) bool { return uuid.MatchString(s) }

// InTx is the package function InTx for an explicit scope.
func (s Scope) InTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	var begin strings.Builder
	begin.WriteString("BEGIN")
	if s.readOnly {
		begin.WriteString(" READ ONLY")
	}
	for name, id := range map[string]string{"user_id": s.UserID, "tenant_id": s.TenantID} {
		if id == "" {
			continue // the policies read an unset variable as nobody
		}
		// The value goes into the SQL text, which saves a round trip per transaction, so
		// nothing but a UUID may pass.
		if !IsUUID(id) {
			return fmt.Errorf("auth: %s is not a UUID", name)
		}
		begin.WriteString("; SET LOCAL basalgo." + name + " = '" + id + "'")
	}
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{BeginQuery: begin.String()}, fn)
}
