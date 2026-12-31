package accounts

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/limit"
)

const exportTimeout = 5 * time.Minute

var exportsPerCompany = limit.Rule{Name: "exports", Max: 10, Window: 24 * time.Hour}

// export sends everything the company has here, as a ZIP with one JSON file for each table.
// Rows go from Postgres to the browser without being collected, so the size of the company
// does not matter to memory.
func (h handler) export(w http.ResponseWriter, r *http.Request) {
	// Each export holds a database connection until the browser has it all.
	select {
	case h.exporting <- struct{}{}:
		defer func() { <-h.exporting }()
	default:
		w.Header().Set("Retry-After", "60")
		httpapi.WriteError(w, r, http.StatusServiceUnavailable, "busy", "Another export is running. Try again in a minute.")
		return
	}
	tenant := auth.From(r.Context()).Tenant
	if allowed, err := h.Limits.Allow(r.Context(), exportsPerCompany, tenant.ID); err != nil {
		httpapi.Fail(w, r, err)
		return
	} else if !allowed {
		httpapi.TooMany(w, r, exportsPerCompany)
		return
	}
	if err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		return audit.Record(r.Context(), tx, "company.export", "exported the company's data")
	}); err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	out := &started{Writer: w}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		// All files show the same moment.
		if _, err := tx.Exec(r.Context(), `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY`); err != nil {
			return err
		}
		tables, err := tenantTables(r.Context(), tx)
		if err != nil {
			return err
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-%s.zip"`, tenant.Slug, time.Now().UTC().Format("2006-01-02")))
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		archive := zip.NewWriter(out)
		for _, table := range tables {
			if err := writeTable(r.Context(), tx, archive, table, tenant.ID); err != nil {
				return fmt.Errorf("%s: %w", table.Sanitize(), err)
			}
		}
		return archive.Close()
	})
	switch {
	case err == nil:
	case out.yes:
		// The answer began as a success. Only a broken connection still tells the browser.
		slog.Error("export interrupted", "error", err)
		panic(http.ErrAbortHandler)
	default:
		w.Header().Del("Content-Disposition")
		httpapi.Fail(w, r, err)
	}
}

type started struct {
	io.Writer
	yes bool
}

func (s *started) Write(b []byte) (int, error) {
	s.yes = true
	return s.Writer.Write(b)
}

// tenantTables lists every table and view with a tenant_id, so a new module is exported the
// day it is added. accounts.erase follows the same rule.
func tenantTables(ctx context.Context, tx pgx.Tx) ([]pgx.Identifier, error) {
	rows, err := tx.Query(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attname = 'tenant_id' AND NOT a.attisdropped
		WHERE c.relkind IN ('r', 'p', 'v') AND NOT c.relispartition
		  AND n.nspname NOT LIKE 'pg\_%' AND n.nspname <> 'information_schema'
		ORDER BY 1, 2`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (pgx.Identifier, error) {
		var schema, name string
		err := row.Scan(&schema, &name)
		return pgx.Identifier{schema, name}, err
	})
}

func writeTable(ctx context.Context, tx pgx.Tx, archive *zip.Writer, table pgx.Identifier, tenantID string) error {
	file, err := archive.CreateHeader(&zip.FileHeader{
		Name: table[0] + "/" + table[1] + ".json", Method: zip.Deflate, Modified: time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	// The file may travel by email, so what signs or opens something stays here.
	// Row-level security also shows a person's own rows in other companies, hence the WHERE.
	rows, err := tx.Query(ctx, `SELECT to_jsonb(t) - ARRAY['tenant_id', 'secret', 'key_hash'] FROM `+table.Sanitize()+` t WHERE tenant_id = $1`, tenantID)
	if err != nil {
		return err
	}
	defer rows.Close()
	separator := "[\n"
	for rows.Next() {
		var row []byte
		if err := rows.Scan(&row); err != nil {
			return err
		}
		if _, err := io.WriteString(file, separator); err != nil {
			return err
		}
		if _, err := file.Write(row); err != nil {
			return err
		}
		separator = ",\n"
	}
	if err := rows.Err(); err != nil {
		return err
	}
	end := "\n]\n"
	if separator == "[\n" {
		end = "[]\n"
	}
	_, err = io.WriteString(file, end)
	return err
}
