package middleware

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/sh3lwan/jobhunter/internal/observability"
)

type flowIDContextKey struct{}

// FlowID returns the HTTP correlation ID attached by RequestLogger.
func FlowID(ctx context.Context) string {
	flowID, _ := ctx.Value(flowIDContextKey{}).(string)
	return flowID
}

// RequestLogger attaches a correlation ID and logs one completion event per
// request without recording authorization headers, query values, or bodies.
func RequestLogger(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flowID := r.Header.Get("X-Flow-ID")
		if flowID == "" {
			flowID = r.Header.Get("X-Request-ID")
		}
		if flowID == "" {
			flowID = uuid.NewString()
		}

		w.Header().Set("X-Request-ID", flowID)
		recorder := &statusRecorder{ResponseWriter: w}
		startedAt := time.Now()
		next.ServeHTTP(recorder, r.WithContext(context.WithValue(r.Context(), flowIDContextKey{}, flowID)))

		status := recorder.status
		if status == 0 {
			status = http.StatusOK
		}
		outcome := "success"
		level := slog.LevelInfo
		if status >= http.StatusInternalServerError {
			outcome = "failure"
			level = slog.LevelError
		} else if status >= http.StatusBadRequest {
			outcome = "failure"
			level = slog.LevelWarn
		}

		observability.Event(r.Context(), level, "http.request.completed", outcome, "HTTP request completed",
			"flow_id", flowID,
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration_ms", time.Since(startedAt).Milliseconds(),
		)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusRecorder) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *statusRecorder) Flush() {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *statusRecorder) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
