package main

import (
	"bytes"
	"testing"
)

func TestSigningKeyCommandUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, env{}, &stdout, &stderr); code != 2 {
		t.Fatalf("exit code %d, want 2", code)
	}
	if got, want := stdout.String(), ""; got != want {
		t.Fatalf("stdout %q, want %q", got, want)
	}
	if got, want := stderr.String(), "usage: go run ./internal/tools/release/signingkey public|secret KEYFILE\n"; got != want {
		t.Fatalf("stderr %q, want %q", got, want)
	}
}
