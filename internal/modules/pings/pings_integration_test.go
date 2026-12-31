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

	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/pings"
)

var schemas = module.Schemas([]module.Module{pings.Module()})

func newAPI(t *testing.T, pool *pgxpool.Pool) http.Handler {
	t.Helper()
	queue, err := jobs.NewInserter(pool)
	if err != nil {
		t.Fatal(err)
	}
	return httpapi.New(pings.Module().Routes(pool, queue), 4, prometheus.NewRegistry())
}

func call(h http.Handler, method, path, body string) (int, map[string]any) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestPingWaitsForTheWorker(t *testing.T) {
	pool := dbtest.Open(t, dbtest.Migrated(t, schemas...).App)
	api := newAPI(t, pool)
	code, created := call(api, "POST", "/v1/pings", `{"message":"ciao"}`)
	if code != http.StatusAccepted {
		t.Fatalf("create = %d %v", code, created)
	}
	path := "/v1/pings/" + created["id"].(string)
	if code, got := call(api, "GET", path, ""); code != 200 || got["message"] != "ciao" || got["processed_at"] != nil {
		t.Fatalf("before the worker = %d %v", code, got)
	}

	workers := river.NewWorkers()
	pings.Module().Jobs(workers, pool)
	client, err := jobs.NewWorker(pool, workers, 2, time.Second, prometheus.NewRegistry())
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
	if code, body := call(newAPI(t, dbtest.Open(t, d.App)), "POST", "/v1/pings", `{"message":"x"}`); code != 500 {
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
		{"POST", "/v1/pings", `{`, 400},
		{"POST", "/v1/pings", `{"message":"x","admin":true}`, 400},
		{"POST", "/v1/pings", `{"message":""}`, 422},
		{"POST", "/v1/pings", `{"message":"a\u0000b"}`, 422},
		{"POST", "/v1/pings", `{"message":"` + strings.Repeat("è", 201) + `"}`, 422},
		{"POST", "/v1/pings", `{"message":"` + strings.Repeat("è", 200) + `"}`, 202},
		{"GET", "/v1/pings/not-a-uuid", ``, 404},
		{"GET", "/v1/pings/00000000-0000-0000-0000-000000000000", ``, 404},
		{"DELETE", "/v1/pings", ``, 405},
	} {
		if code, body := call(api, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s %s %.40s = %d %v, want %d", tc.method, tc.path, tc.body, code, body, tc.want)
		}
	}
}
