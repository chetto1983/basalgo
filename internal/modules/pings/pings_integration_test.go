//go:build integration

package pings_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/idempotency"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/pings"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

var schemas = module.Schemas([]module.Module{idempotency.Module(), webhooks.Module(true), pings.Module()})

// members signs everyone in as a member of the company they name, which has a fixed ID.
type members struct{}

func (members) AuthenticateKey(context.Context, string, string) (*auth.Principal, error) {
	return nil, nil
}

func (members) Authenticate(_ context.Context, _, slug string) (*auth.Principal, error) {
	const user = "11111111-1111-1111-1111-111111111111"
	ids := map[string]string{"a": "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "b": "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"}
	return &auth.Principal{UserID: user, Tenant: &auth.Tenant{ID: ids[slug], Slug: slug, Role: auth.Member}}, nil
}

func newAPI(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	return apitest.New(t, pool, members{}, apitest.Unlimited{}, pings.Module())
}

func call(h http.Handler, method, path, body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.AddCookie(&http.Cookie{Name: "session", Value: "any"})
	h.ServeHTTP(rec, r)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestPingWaitsForTheWorker(t *testing.T) {
	pool := dbtest.Open(t, dbtest.Migrated(t, schemas...).App)
	api := newAPI(t, pool)
	code, created := call(api, "POST", "/v1/companies/a/pings", `{"message":"ciao"}`)
	if code != http.StatusAccepted {
		t.Fatalf("create = %d %v", code, created)
	}
	id := created["id"].(string)
	path := "/v1/companies/a/pings/" + id
	if code, got := call(api, "GET", "/v1/companies/b/pings/"+id, ""); code != 404 {
		t.Fatalf("another company reads it = %d %v", code, got)
	}
	if code, got := call(api, "GET", path, ""); code != 200 || got["message"] != "ciao" || got["processed_at"] != nil {
		t.Fatalf("before the worker = %d %v", code, got)
	}

	workers := river.NewWorkers()
	pings.Module().Jobs(workers, pool)
	client, err := jobs.NewWorker(pool, workers, nil, 2, time.Second, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := client.Stop(context.Background()); err != nil {
			t.Error(err)
		}
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if _, got := call(api, "GET", path, ""); got["processed_at"] != nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the job did not run")
		}
	}
}

func TestFailedEnqueueStoresNothing(t *testing.T) {
	d := dbtest.Migrated(t, schemas...)
	owner := dbtest.Open(t, d.Migrate)
	if _, err := owner.Exec(context.Background(), `REVOKE INSERT ON river.river_job FROM basalgo_app`); err != nil {
		t.Fatal(err)
	}
	if code, body := call(newAPI(t, dbtest.Open(t, d.App)), "POST", "/v1/companies/a/pings", `{"message":"x"}`); code != 500 {
		t.Fatalf("create = %d %v", code, body)
	}
	var rows int
	if err := owner.QueryRow(context.Background(), `SELECT count(*) FROM pings.pings`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows = %d, %v: a ping was stored without its job", rows, err)
	}
}

func TestInvalidRequests(t *testing.T) {
	api := newAPI(t, dbtest.Open(t, dbtest.Migrated(t, schemas...).App))
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/v1/companies/a/pings", `{`, 400},
		{"POST", "/v1/companies/a/pings", `{"message":"x","admin":true}`, 400},
		{"POST", "/v1/companies/a/pings", `{"message":""}`, 422},
		{"POST", "/v1/companies/a/pings", `{"message":"a\u0000b"}`, 422},
		{"POST", "/v1/companies/a/pings", `{"message":"` + strings.Repeat("è", 201) + `"}`, 422},
		{"POST", "/v1/companies/a/pings", `{"message":"` + strings.Repeat("è", 200) + `"}`, 202},
		{"GET", "/v1/companies/a/pings/not-a-uuid", ``, 404},
		{"GET", "/v1/companies/a/pings/00000000-0000-0000-0000-000000000000", ``, 404},
		{"DELETE", "/v1/companies/a/pings", ``, 405},
	} {
		if code, body := call(api, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s %s %.40s = %d %v, want %d", tc.method, tc.path, tc.body, code, body, tc.want)
		}
	}
}
