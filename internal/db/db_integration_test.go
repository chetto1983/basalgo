//go:build integration

package db_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/jobs"
)

func schema(name string) db.Schema {
	return db.Schema{Name: name, Migrations: fstest.MapFS{
		"0001_create.up.sql": {Data: []byte(`CREATE TABLE ` + name + `.notes (id int); GRANT SELECT ON ` + name + `.notes TO basalgo_app`)},
		"0002_text.up.sql":   {Data: []byte(`ALTER TABLE ` + name + `.notes ADD COLUMN body text`)},
	}}
}

// Both start at version 1: modules number their migrations independently.
var notes, other = schema("notes"), schema("other")

func TestConcurrentMigrationsAllSucceed(t *testing.T) {
	d := dbtest.Migrated(t, notes) // roles exist from here on
	fresh := dbtest.Empty(t)
	owner := dbtest.Open(t, d.Bootstrap)
	name := strings.TrimPrefix(fresh.App[strings.LastIndex(fresh.App, "/"):strings.LastIndex(fresh.App, "?")], "/")
	if _, err := owner.Exec(context.Background(), `GRANT CREATE ON DATABASE `+name+` TO `+db.MigrateRole); err != nil {
		t.Fatal(err)
	}
	// No bootstrap URL: this is the managed-Postgres path, where the roles already exist.
	results := make(chan error)
	for range 4 {
		go func() {
			results <- db.Migrate(context.Background(), "", fresh.Migrate, "", []db.Schema{notes, other}, jobs.Migrate)
		}()
	}
	for range 4 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	pool := dbtest.Open(t, fresh.App)
	if err := errors.Join(db.CheckMigrated(context.Background(), pool, []db.Schema{notes, other}), jobs.CheckMigrated(context.Background(), pool)); err != nil {
		t.Fatal(err)
	}
}

func TestStartupRefusesAnUnmigratedDatabase(t *testing.T) {
	dbtest.Migrated(t, notes) // creates the roles
	pool := dbtest.Open(t, dbtest.Empty(t).App)
	if err := db.CheckMigrated(context.Background(), pool, []db.Schema{notes}); err == nil {
		t.Error("missing schema accepted")
	}
	if err := jobs.CheckMigrated(context.Background(), pool); err == nil {
		t.Error("missing river schema accepted")
	}
}

func TestSchemaVersionCheck(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Migrated(t, notes)
	owner, app := dbtest.Open(t, d.Migrate), dbtest.Open(t, d.App)
	for _, tc := range []struct {
		name, set string
		ok        bool
	}{
		{"behind", `version = 1, dirty = false`, false},
		{"dirty", `version = 1000, dirty = true`, false},
		{"ahead, as during a rollout", `version = 1000, dirty = false`, true},
	} {
		if _, err := owner.Exec(ctx, `UPDATE notes.schema_migrations SET `+tc.set); err != nil {
			t.Fatal(err)
		}
		if err := db.CheckMigrated(ctx, app, []db.Schema{notes}); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestRLSBypassingRolesAreRefused(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Migrated(t, notes)
	owner := dbtest.Open(t, d.Migrate)
	if _, err := owner.Exec(ctx, `CREATE TABLE notes.protected (id int); ALTER TABLE notes.protected ENABLE ROW LEVEL SECURITY`); err != nil {
		t.Fatal(err)
	}
	if err := db.VerifyRLSEnforced(ctx, dbtest.Open(t, d.App)); err != nil {
		t.Errorf("app role refused: %v", err)
	}
	for name, url := range map[string]string{"superuser": d.Bootstrap, "table owner": d.Migrate} {
		if err := db.VerifyRLSEnforced(ctx, dbtest.Open(t, url)); !errors.Is(err, db.ErrRLSBypass) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func TestAppRoleCannotChangeTheSchema(t *testing.T) {
	app := dbtest.Open(t, dbtest.Migrated(t, notes).App)
	for _, statement := range []string{
		`CREATE TABLE notes.x (id int)`,
		`CREATE TABLE river.x (id int)`,
		`CREATE SCHEMA x`,
		`UPDATE notes.schema_migrations SET version = 0`,
		`DELETE FROM notes.notes`,
	} {
		if _, err := app.Exec(context.Background(), statement); err == nil {
			t.Errorf("allowed: %s", statement)
		}
	}
}

func TestOpenErrorHidesThePassword(t *testing.T) {
	d := dbtest.Migrated(t, notes)
	_, err := db.Open(context.Background(), strings.Replace(d.App, "test-only", "wrong-secret", 1), 1)
	if err == nil || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("Open = %v", err)
	}
}

func TestSchemaNamesAreNotSQL(t *testing.T) {
	for _, name := range []string{"", "Notes", "a b", "x; DROP SCHEMA river", `a"b`} {
		if err := db.Migrate(context.Background(), "", "", "", []db.Schema{{Name: name}}); err == nil || !strings.Contains(err.Error(), "schema name") {
			t.Errorf("%q: %v", name, err)
		}
	}
}
