//go:build integration

package limit

import (
	"context"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/chetto1983/basalgo/internal/testenv"
)

func open(t *testing.T) *Limiter {
	t.Helper()
	l, err := Open(context.Background(), testenv.Require(t, "BASALGO_TEST_REDIS_URL"), prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

func TestReplicasShareTheCount(t *testing.T) {
	a, b := open(t), open(t)
	rule, key, ctx := Rule{"test", 2, 300 * time.Millisecond}, rand.Text(), context.Background()
	for i, l := range []*Limiter{a, b, a} {
		ok, err := l.Allow(ctx, rule, key)
		if err != nil || ok != (i < 2) {
			t.Fatalf("event %d: %t, %v", i+1, ok, err)
		}
	}
	if ok, err := a.Allow(ctx, rule, rand.Text()); err != nil || !ok {
		t.Fatalf("another key: %t, %v", ok, err)
	}
	time.Sleep(350 * time.Millisecond)
	if ok, err := b.Allow(ctx, rule, key); err != nil || !ok {
		t.Fatalf("after the window: %t, %v", ok, err)
	}
}

func TestOutageIsReportedAndDoesNotPileUp(t *testing.T) {
	l := open(t)
	_ = l.redis.Close()
	rule, ctx := Rule{"test", 1, time.Minute}, context.Background()
	start := time.Now()
	for range 1000 {
		if ok, err := l.Allow(ctx, rule, "k"); ok || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("Allow = %t, %v", ok, err)
		}
	}
	if took := time.Since(start); took > pause {
		t.Errorf("1000 calls during an outage took %s", took)
	}
}
