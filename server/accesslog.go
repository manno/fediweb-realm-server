package server

import (
	"log/slog"
	"net/http"
	"time"
)

// logRequests logs each request at debug level: method, route pattern, status and duration.
// It logs the matched route (e.g. "GET /groups/{id}/items"), never the path or query, so ids
// and tokens in URLs stay out of the logs.
func (r *Realm) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if !r.Log.Enabled(req.Context(), slog.LevelDebug) {
			next.ServeHTTP(w, req)
			return
		}
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, req)
		_, route := r.Mux.Handler(req)
		if route == "" {
			route = "(none)"
		}
		if sw.status == 0 {
			sw.status = http.StatusOK
		}
		r.Log.LogAttrs(req.Context(), slog.LevelDebug, "request",
			slog.String("method", req.Method), slog.String("route", route),
			slog.Int("status", sw.status), slog.Duration("took", time.Since(start)))
	})
}

// statusWriter records the response status. It passes Flush through for SSE streams.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
