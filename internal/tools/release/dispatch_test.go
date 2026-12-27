package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRecordBinariesRejectsExtraArguments(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	args := []string{"record-binaries", t.TempDir(), "v1.2.3", "manifest.json", "extra"}
	if code := run(args, nil, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage: release record-binaries") {
		t.Fatalf("record-binaries returned %d: %s", code, stderr.String())
	}
}
