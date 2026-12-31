package webhooks

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/audit"
	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/netguard"
	"github.com/chetto1983/basalgo/internal/web"
)

// waits separate the attempts, as Standard Webhooks suggests. Together they last over a day.
var waits = []time.Duration{5 * time.Second, 5 * time.Minute, 30 * time.Minute, 2 * time.Hour, 5 * time.Hour, 10 * time.Hour, 10 * time.Hour}

func newClient(allowPrivate bool) *http.Client {
	dialer := netguard.Dialer()
	if allowPrivate {
		dialer = &net.Dialer{Timeout: 5 * time.Second}
	}
	return &http.Client{
		Timeout: 10 * time.Second,
		// No proxy from the environment: behind one, the dialer would check the proxy's address.
		Transport: &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: 5 * time.Second, MaxIdleConns: 20, IdleConnTimeout: 30 * time.Second},
		// A redirect counts as a failure: the customer gave us this address, not the other.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

const secretPrefix = "whsec_"

func newSecret() string {
	key := make([]byte, 24)
	_, _ = rand.Read(key) // never fails
	return secretPrefix + base64.StdEncoding.EncodeToString(key)
}

func sign(secret, id, timestamp, body string) (string, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = io.WriteString(mac, id+"."+timestamp+"."+body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

type deliverArgs struct {
	TenantID   string `json:"tenant_id"`
	DeliveryID string `json:"delivery_id"`
}

func (deliverArgs) Kind() string { return "webhooks.deliver" }

// InsertOpts keeps slow receivers away from the other jobs.
func (deliverArgs) InsertOpts() river.InsertOpts { return river.InsertOpts{Queue: jobs.OutsideQueue} }

type deliverer struct {
	river.WorkerDefaults[deliverArgs]
	pool *pgxpool.Pool
	http *http.Client
}

type delivery struct {
	ID, EndpointID, URL, Secret, Body string
	Attempts                          int
	Disabled                          bool
}

// Work makes one attempt. A receiver that does not answer is not an error of ours, so the
// next attempt is a snooze: errors stay a sign that something here is broken.
func (d *deliverer) Work(ctx context.Context, job *river.Job[deliverArgs]) error {
	scope := auth.Scope{TenantID: job.Args.TenantID}
	var v delivery
	err := scope.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT d.id::text, e.id::text, e.url, e.secret, d.body, d.attempts, e.disabled_at IS NOT NULL
			FROM webhooks.deliveries d JOIN webhooks.endpoints e ON e.id = d.endpoint_id
			WHERE d.id = $1 AND d.state = 'waiting'`, job.Args.DeliveryID).
			Scan(&v.ID, &v.EndpointID, &v.URL, &v.Secret, &v.Body, &v.Attempts, &v.Disabled)
	})
	if db.IsNoRows(err) {
		return nil // deleted with its address, or already finished
	}
	if err != nil {
		return err
	}
	state, result := "failed", "not sent: the address was turned off"
	if !v.Disabled {
		v.Attempts++
		ok := false
		if ok, result, err = d.send(ctx, v); err != nil {
			return err
		}
		switch {
		case ok:
			state = "delivered"
		case v.Attempts <= len(waits):
			state = "waiting"
		}
	}
	if err := scope.InTx(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE webhooks.deliveries SET state = $2, attempts = $3, result = $4, finished_at = CASE WHEN $2 <> 'waiting' THEN now() END
			WHERE id = $1`, v.ID, state, v.Attempts, result); err != nil || state != "failed" || v.Disabled {
			return err
		}
		return giveUp(ctx, tx, v)
	}); err != nil {
		return err
	}
	if state == "waiting" {
		return river.JobSnooze(waits[v.Attempts-1])
	}
	return nil
}

// giveUp turns the address off when nothing arrived there since the message was made.
func giveUp(ctx context.Context, tx pgx.Tx, v delivery) error {
	tag, err := tx.Exec(ctx, `
		UPDATE webhooks.endpoints e SET disabled_at = now()
		WHERE e.id = $1 AND e.disabled_at IS NULL AND NOT EXISTS (
			SELECT FROM webhooks.deliveries d WHERE d.endpoint_id = e.id AND d.state = 'delivered'
			AND d.finished_at > (SELECT created_at FROM webhooks.deliveries WHERE id = $2))`, v.EndpointID, v.ID)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return audit.Record(ctx, tx, "webhook.disable", fmt.Sprintf("turned off the webhook to %s after %d failed attempts", v.URL, v.Attempts))
}

// send reports whether the receiver took the message, and what it answered. err is ours.
func (d *deliverer) send(ctx context.Context, v delivery) (ok bool, result string, err error) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	signature, err := sign(v.Secret, v.ID, timestamp, v.Body)
	if err != nil {
		return false, "", err
	}
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, v.URL, strings.NewReader(v.Body))
	if err != nil {
		return false, "", err
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("User-Agent", web.Product+"-Webhooks")
	r.Header.Set("webhook-id", v.ID)
	r.Header.Set("webhook-timestamp", timestamp)
	r.Header.Set("webhook-signature", signature)
	res, err := d.http.Do(r) //nolint:gosec // the address is the customer's, and netguard keeps it public
	if err != nil {
		if ctx.Err() != nil {
			return false, "", ctx.Err() // we are stopping: this attempt does not count
		}
		return false, reason(err), nil
	}
	// A short answer is read, so that the connection can be used again.
	_, _ = io.CopyN(io.Discard, res.Body, 4<<10)
	_ = res.Body.Close()
	return res.StatusCode/100 == 2, "answered " + strconv.Itoa(res.StatusCode), nil
}

// reason says what went wrong without the addresses that an error contains: they would tell a
// customer about our network.
func reason(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	switch {
	case errors.Is(err, netguard.ErrBlocked):
		return "the address is not public"
	case errors.As(err, &dns):
		return "the name was not found"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "no answer in time"
	default:
		return "could not connect"
	}
}
