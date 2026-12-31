package db

import (
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// IsUniqueViolation reports whether err is a duplicate key.
func IsUniqueViolation(err error) bool {
	violation, ok := errors.AsType[*pgconn.PgError](err)
	return ok && violation.Code == "23505"
}

// IsNoRows reports whether a query that needed a row found none.
func IsNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }
