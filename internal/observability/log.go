// Package observability configures JSON logs and stable lifecycle events.
package observability

import (
	"context"
	"io"
	"log"
	"log/slog"
	"os"
	"strings"
)

// Configure installs a JSON slog handler and bridges legacy log.Printf calls
// into it. The returned logger is kept for components that still accept a
// *log.Logger dependency.
func Configure(service string) *log.Logger {
	level := slog.LevelInfo
	switch strings.ToLower(os.Getenv("LOG_LEVEL")) {
	case "debug":
		level = slog.LevelDebug
	case "warn", "warning":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, attr slog.Attr) slog.Attr {
			switch attr.Key {
			case slog.TimeKey:
				attr.Key = "timestamp"
			case slog.MessageKey:
				attr.Key = "message"
			}
			return attr
		},
	})
	logger := slog.New(handler).With("service", service)
	slog.SetDefault(logger)

	writer := &legacyWriter{logger: logger}
	log.SetFlags(0)
	log.SetOutput(writer)

	return log.New(writer, "", 0)
}

// Event emits the fields used by the flow dashboard. IDs deliberately remain
// JSON fields instead of Loki stream labels, where they would create excessive
// cardinality.
func Event(ctx context.Context, level slog.Level, event, outcome, message string, attrs ...any) {
	fields := []any{"event", event}
	if outcome != "" {
		fields = append(fields, "outcome", outcome)
	}
	fields = append(fields, attrs...)
	slog.Log(ctx, level, message, fields...)
}

type legacyWriter struct {
	logger *slog.Logger
}

var _ io.Writer = (*legacyWriter)(nil)

func (w *legacyWriter) Write(data []byte) (int, error) {
	message := strings.TrimSpace(string(data))
	lower := strings.ToLower(message)
	level := slog.LevelInfo

	switch {
	case strings.Contains(lower, "error"), strings.Contains(lower, "failed"),
		strings.Contains(lower, "fatal"), strings.Contains(lower, "panic"):
		level = slog.LevelError
	case strings.Contains(lower, "warn"), strings.Contains(lower, "retry"),
		strings.Contains(lower, "unreachable"):
		level = slog.LevelWarn
	}

	w.logger.Log(context.Background(), level, message)
	return len(data), nil
}
