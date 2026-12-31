package auth

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestRoleIncludes(t *testing.T) {
	for _, tc := range []struct {
		have, need Role
		want       bool
	}{
		{Owner, Admin, true}, {Admin, Admin, true}, {Member, Admin, false}, {Admin, Owner, false},
		{"", Member, false}, {"root", Member, false}, {Owner, "root", false}, {"", "", false},
	} {
		if got := tc.have.Includes(tc.need); got != tc.want {
			t.Errorf("%q includes %q = %t", tc.have, tc.need, got)
		}
	}
}

func TestInTxRefusesBeforeTouchingTheDatabase(t *testing.T) {
	fn := func(pgx.Tx) error { t.Error("ran"); return nil }
	if err := InTx(context.Background(), nil, fn); err == nil {
		t.Error("ran without a principal")
	}
	if err := (Scope{TenantID: "x'; DROP TABLE t; --"}).InTx(context.Background(), nil, fn); err == nil {
		t.Error("accepted a tenant that is not a UUID")
	}
}
