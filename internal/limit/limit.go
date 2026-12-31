// Package limit counts events in Redis, so that every replica shares the same limits.
package limit

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/chetto1983/basalgo/internal/redact"
	"github.com/chetto1983/basalgo/internal/wait"
)

// ErrUnavailable means Redis could not answer. The caller decides: general traffic goes on,
// sign-in stops.
var ErrUnavailable = errors.New("rate limiter unavailable")

// pause is how long Redis is left alone after a failure. Without it each request would wait
// for its own timeout and an outage would fill every slot of the API.
const pause = time.Second

// Rule allows Max events per Window for each key.
type Rule struct {
	Name   string
	Max    int64
	Window time.Duration
}

// Limiter is safe for concurrent use.
type Limiter struct {
	redis    *redis.Client
	resumeAt atomic.Int64
	failures prometheus.Counter
}

// Open connects to Redis, and fails when it does not answer.
func Open(ctx context.Context, url string, metrics prometheus.Registerer) (*Limiter, error) {
	opts, err := redis.ParseURL(url)
	if err != nil {
		return nil, errors.New("redis url: " + redact.Error(err))
	}
	opts.DialTimeout = 500 * time.Millisecond
	opts.ReadTimeout = 200 * time.Millisecond
	opts.WriteTimeout = 200 * time.Millisecond
	opts.MaxRetries = -1 // none: a late count is worth less than a fast answer
	client := redis.NewClient(opts)
	ping := func(ctx context.Context) error { return client.Ping(ctx).Err() }
	if err := wait.Until(ctx, unreachable, ping); err != nil {
		_ = client.Close()
		return nil, errors.New("redis ping: " + redact.Error(err))
	}
	l := &Limiter{redis: client, failures: prometheus.NewCounter(prometheus.CounterOpts{
		Name: "rate_limiter_failures_total", Help: "Times Redis failed and was left alone for a second.",
	})}
	metrics.MustRegister(l.failures)
	return l, nil
}

// unreachable is any failure but an answer from Redis, such as a wrong password.
func unreachable(err error) bool {
	var answer redis.Error
	return !errors.As(err, &answer)
}

// Close releases the connections.
func (l *Limiter) Close() error { return l.redis.Close() }

// The window starts at the first event of a key. PEXPIRE runs in the same script as the
// INCR that created the key, so no key can be left without an expiry.
var count = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return n`)

// Allow counts one event and reports whether key is still within the rule.
func (l *Limiter) Allow(ctx context.Context, rule Rule, key string) (bool, error) {
	if time.Now().UnixNano() < l.resumeAt.Load() {
		return false, ErrUnavailable
	}
	n, err := count.Run(ctx, l.redis, []string{"limit:" + rule.Name + ":" + key}, rule.Window.Milliseconds()).Int64()
	if err != nil {
		if ctx.Err() == nil {
			l.resumeAt.Store(time.Now().Add(pause).UnixNano())
			l.failures.Inc()
			slog.Error("rate limiter", "error", err)
		}
		return false, ErrUnavailable
	}
	return n <= rule.Max, nil
}
