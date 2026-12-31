package wait

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

var errDown, errDenied = errors.New("down"), errors.New("denied")

func isDown(err error) bool { return errors.Is(err, errDown) }

func TestUntil(t *testing.T) {
	for name, c := range map[string]struct {
		up    time.Duration // when the dependency starts answering
		then  error
		want  error
		after time.Duration
	}{
		"already up":        {0, nil, nil, 0},
		"up later":          {2 * time.Second, nil, nil, 2 * time.Second},
		"never up":          {time.Hour, nil, errDown, limit},
		"refuses, no retry": {0, errDenied, errDenied, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				err := Until(t.Context(), isDown, func(context.Context) error {
					if time.Since(start) < c.up {
						return errDown
					}
					return c.then
				})
				if !errors.Is(err, c.want) || time.Since(start) != c.after {
					t.Errorf("%v after %s, want %v after %s", err, time.Since(start), c.want, c.after)
				}
			})
		})
	}
}
