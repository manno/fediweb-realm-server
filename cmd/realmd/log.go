package main

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

// newLogger builds the realm's logger from REALM_LOG_FORMAT ("text", the default, or "json")
// and REALM_LOG_LEVEL ("debug", "info", the default, "warn" or "error").
func newLogger(w io.Writer, format, level string) (*slog.Logger, error) {
	var lv slog.Level
	if level != "" {
		if err := lv.UnmarshalText([]byte(level)); err != nil {
			return nil, fmt.Errorf("REALM_LOG_LEVEL: %w", err)
		}
	}
	opts := &slog.HandlerOptions{Level: lv}
	switch strings.ToLower(format) {
	case "", "text":
		return slog.New(slog.NewTextHandler(w, opts)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, opts)), nil
	default:
		return nil, fmt.Errorf("REALM_LOG_FORMAT: %q is not text or json", format)
	}
}
