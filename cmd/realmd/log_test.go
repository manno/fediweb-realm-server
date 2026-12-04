package main

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestNewLogger(t *testing.T) {
	var buf bytes.Buffer
	l, err := newLogger(&buf, "json", "warn")
	if err != nil {
		t.Fatal(err)
	}
	l.Info("hidden")
	l.Warn("shown", "k", "v")
	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil || m["msg"] != "shown" || m["k"] != "v" {
		t.Fatalf("got %q (%v)", buf.String(), err)
	}
	if _, err := newLogger(&buf, "xml", ""); err == nil {
		t.Fatal("bad format accepted")
	}
	if _, err := newLogger(&buf, "", "loud"); err == nil {
		t.Fatal("bad level accepted")
	}
}
