//go:build integration

package modules_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/config"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules"
)

func TestPlanLimitsPeople(t *testing.T) {
	d := dbtest.Migrated(t, module.Schemas(enabled)...)
	pool, owner := dbtest.Open(t, d.App), dbtest.Open(t, d.Migrate)
	api := apitest.New(t, pool, modules.Sessions(pool, nil), apitest.Unlimited{}, enabled...)
	anna := apitest.SignIn(t, api, pool, "anna@example.com")
	company := "/c/" + anna.CreateCompany(t, "Acme")
	invite := func(name string) int {
		return anna.Post(company+"/invitations", "email", name+"@example.com", "role", "member").Code
	}
	for name, want := range map[string]int{"bruno": 303, "carla": 303} {
		if got := invite(name); got != want {
			t.Fatalf("invite %s = %d", name, got)
		}
	}
	if got := invite("dario"); got != http.StatusUnprocessableEntity {
		t.Errorf("a fourth person on the free plan = %d", got)
	}
	if got := invite("bruno"); got != http.StatusSeeOther {
		t.Errorf("inviting the same person again = %d", got)
	}
	if !strings.Contains(anna.Get(company).Body.String(), company+"/billing") {
		t.Error("the owner finds no way to pay")
	}
	if _, err := owner.Exec(context.Background(), `INSERT INTO billing.companies (tenant_id, plan) SELECT id, 'pro' FROM accounts.tenants`); err != nil {
		t.Fatal(err)
	}
	if got := invite("dario"); got != http.StatusSeeOther {
		t.Errorf("a fourth person on the paid plan = %d", got)
	}

	// Where nothing is sold, nothing is limited.
	free := must(modules.Enabled(config.Config{}))
	anna.API = apitest.New(t, pool, modules.Sessions(pool, nil), apitest.Unlimited{}, free...)
	if _, err := owner.Exec(context.Background(), `DELETE FROM billing.companies`); err != nil {
		t.Fatal(err)
	}
	if got := invite("elena"); got != http.StatusSeeOther {
		t.Errorf("without billing = %d", got)
	}
}
