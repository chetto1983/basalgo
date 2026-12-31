package accounts

import (
	"math"
	"net/http"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/web"
)

type activityView struct {
	Company *auth.Tenant
	Events  []audit.Event
	// Older is where the next page starts, or 0.
	Older int64
}

func (h handler) showActivity(w http.ResponseWriter, r *http.Request) {
	before := int64(math.MaxInt64)
	if raw := r.URL.Query().Get("before"); raw != "" {
		var err error
		if before, err = strconv.ParseInt(raw, 10, 64); err != nil {
			notFound(w, r)
			return
		}
	}
	v := activityView{Company: auth.From(r.Context()).Tenant}
	err := auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) (err error) {
		v.Events, err = audit.List(r.Context(), tx, before)
		return err
	})
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	if len(v.Events) == audit.PageSize {
		v.Older = v.Events[audit.PageSize-1].ID
	}
	web.Render(w, r, http.StatusOK, h.activity, v)
}
