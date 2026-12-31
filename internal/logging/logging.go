// Package logging builds the JSON logger every process uses.
package logging

import (
	"fmt"
	"io"
	"log/slog"

	"github.com/chetto1983/basalgo/internal/redact"
)

// New returns a JSON logger that redacts credentials in the message and in every value.
func New(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{ReplaceAttr: redactAttr}))
}

func redactAttr(_ []string, a slog.Attr) slog.Attr {
	value := a.Value.Resolve()
	switch value.Kind() {
	case slog.KindString:
		a.Value = slog.StringValue(redact.String(value.String()))
	case slog.KindAny:
		switch raw := value.Any().(type) {
		case error:
			a.Value = slog.StringValue(redact.String(raw.Error()))
		case fmt.Stringer:
			a.Value = slog.StringValue(redact.String(raw.String()))
		}
	}
	return a
}
