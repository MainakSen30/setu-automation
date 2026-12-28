// Package platform holds process-level building blocks shared across the
// application, starting with structured logging.
package platform

import (
	"io"
	"log/slog"
)

// NewLogger returns a JSON structured logger that writes to w at info level.
func NewLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
}
