package logging

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/chetto1983/basalgo/internal/redact"
)

type secretStringer string

func (s secretStringer) String() string { return string(s) }

type secretLogValuer string

func (s secretLogValuer) LogValue() slog.Value { return slog.StringValue(string(s)) }

func TestLoggerRedactsEveryValueKind(t *testing.T) {
	var logs bytes.Buffer
	New(&logs).Info("dial redis://:message-secret@cache",
		"string", "postgres://user:string-secret@host/db",
		slog.Any("error", errors.New("password=error-secret")),
		slog.Any("stringer", secretStringer("password=stringer-secret")),
		slog.Any("valuer", secretLogValuer("client_secret=valuer-secret")),
		slog.Group("nested", slog.Any("err", fmt.Errorf("bearer nested-secret"))),
	)
	if strings.Contains(logs.String(), "-secret") {
		t.Fatalf("log leaked a credential: %s", logs.String())
	}
	if got := strings.Count(logs.String(), redact.Placeholder); got != 6 {
		t.Fatalf("redactions = %d, want 6: %s", got, logs.String())
	}
}
