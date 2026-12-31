package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stripe/stripe-go/v87"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
)

// webhook hears that something changed. Stripe sends events twice, late and out of order, so
// what the event says is ignored: a job asks Stripe how things are now. Repeating that is
// harmless.
func (h handler) webhook(w http.ResponseWriter, r *http.Request) {
	refuse := func(err error) {
		slog.Warn("webhook refused", "error", err)
		httpapi.WriteError(w, r, http.StatusBadRequest, "invalid_webhook", "This did not come from Stripe.")
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	// The endpoint in Stripe may have another API version. The one field read is in all of them.
	event, err := stripe.ConstructEvent(body, r.Header.Get("Stripe-Signature"), h.webhookSecret, stripe.WithIgnoreAPIVersionMismatch())
	if err != nil {
		refuse(err)
		return
	}
	if strings.HasPrefix(string(event.Type), "customer.subscription.") {
		var changed struct {
			Customer string `json:"customer"`
		}
		if err := json.Unmarshal(event.Data.Raw, &changed); err != nil {
			refuse(err)
			return
		}
		if _, err := h.Queue.Insert(r.Context(), syncArgs{changed.Customer}, nil); err != nil {
			httpapi.Fail(w, r, err) // Stripe tries again
			return
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// books keeps our copy of what Stripe knows.
type books struct {
	pool   *pgxpool.Pool
	seller seller
}

// sync copies the company's subscription from Stripe.
func (b books) sync(ctx context.Context, tenantID string) error {
	return auth.Scope{TenantID: tenantID}.InTx(ctx, b.pool, func(tx pgx.Tx) error {
		// The row stays locked while Stripe answers. Otherwise, of two syncs, the one that
		// asked first could write last.
		var customerID, before string
		if err := tx.QueryRow(ctx, `SELECT customer_id, plan FROM billing.companies WHERE tenant_id = $1 AND customer_id IS NOT NULL FOR UPDATE`, tenantID).
			Scan(&customerID, &before); err != nil {
			return err
		}
		now, err := b.seller.current(ctx, customerID)
		if err != nil {
			return err
		}
		if now.more > 0 {
			slog.Error("a company pays for several subscriptions", "customer", customerID, "count", now.more+1)
		}
		if now.plan == "" {
			now.plan = Plans[0].Key
		}
		if _, err := tx.Exec(ctx, `
			UPDATE billing.companies SET plan = $1, status = $2, period_end = $3, ends_at = $4, trial_used = trial_used OR $2 <> ''
			WHERE tenant_id = $5`,
			now.plan, now.status, now.periodEnd, now.endsAt, tenantID); err != nil || now.plan == before {
			return err
		}
		return audit.Record(ctx, tx, "plan.change",
			fmt.Sprintf("changed the plan from %s to %s", planOf(before).Name, planOf(now.plan).Name))
	})
}

// forget deletes the customer at Stripe, which ends its subscriptions at once. Stripe keeps
// the invoices.
func (b books) forget(ctx context.Context, tenantID string) error {
	var customerID *string
	err := auth.Scope{TenantID: tenantID}.InTx(ctx, b.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT customer_id FROM billing.companies WHERE tenant_id = $1`, tenantID).Scan(&customerID)
	})
	if db.IsNoRows(err) || err == nil && customerID == nil {
		return nil
	}
	if err != nil {
		return err
	}
	return b.seller.deleteCustomer(ctx, *customerID)
}

type syncArgs struct {
	CustomerID string `json:"customer_id"`
}

func (syncArgs) Kind() string { return "billing.sync" }

type syncer struct {
	river.WorkerDefaults[syncArgs]
	books
}

func (s *syncer) Work(ctx context.Context, job *river.Job[syncArgs]) error {
	var tenantID *string
	if err := s.pool.QueryRow(ctx, `SELECT billing.company_of($1)::text`, job.Args.CustomerID).Scan(&tenantID); err != nil {
		return err
	}
	if tenantID == nil {
		slog.Info("the Stripe account has a customer that is not ours", "customer", job.Args.CustomerID)
		return nil
	}
	return s.sync(ctx, *tenantID)
}

type checkArgs struct{}

func (checkArgs) Kind() string { return "billing.check" }

// checker asks again about companies whose webhook never came.
type checker struct {
	river.WorkerDefaults[checkArgs]
	pool *pgxpool.Pool
}

func (c *checker) Work(ctx context.Context, _ *river.Job[checkArgs]) error {
	rows, err := c.pool.Query(ctx, `SELECT billing.overdue()`)
	if err != nil {
		return err
	}
	overdue, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(overdue) == 0 {
		return err
	}
	again := make([]river.InsertManyParams, len(overdue))
	for i, customerID := range overdue {
		again[i].Args = syncArgs{customerID}
	}
	_, err = river.ClientFromContext[pgx.Tx](ctx).InsertMany(ctx, again)
	return err
}
