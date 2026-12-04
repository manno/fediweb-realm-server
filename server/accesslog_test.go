package server

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"fediweb/realm/config"
)

func TestRequestLogShowsRouteNotPath(t *testing.T) {
	r, err := New(config.Config{BaseURL: "http://realm.test", Name: "t"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var buf bytes.Buffer
	r.Log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/visitors/secret-id?token=abc", nil))
	out := buf.String()
	if !strings.Contains(out, `route="GET /visitors/{vid}"`) || !strings.Contains(out, "status=") {
		t.Fatalf("log line: %s", out)
	}
	if strings.Contains(out, "secret-id") || strings.Contains(out, "abc") {
		t.Fatalf("path or query leaked into the log: %s", out)
	}

	buf.Reset()
	r.Log = slog.New(slog.NewTextHandler(&buf, nil)) // info: no request lines
	r.Handler().ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/health", nil))
	if buf.Len() != 0 {
		t.Fatalf("request logged at info level: %s", buf.String())
	}
}
