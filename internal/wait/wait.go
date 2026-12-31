// Package wait lets a starting process outlast a dependency that is starting too.
package wait

import (
	"context"
	"time"
)

const (
	limit = 30 * time.Second
	pause = 500 * time.Millisecond
)

// Until calls try until it succeeds, fails for good or 30 seconds pass, and returns its last
// error. Kubernetes gives no start order, and lets a new pod through a network policy only
// some moments after it starts. Exiting instead would cost a restart and its back-off.
func Until(ctx context.Context, temporary func(error) bool, try func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		err := try(ctx)
		if err == nil || !temporary(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(pause):
		}
	}
}
