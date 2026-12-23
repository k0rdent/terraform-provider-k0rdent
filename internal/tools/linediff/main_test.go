package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareDistinguishesEqualDifferentAndUnreadableFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	oldName, newName := filepath.Join(dir, "old"), filepath.Join(dir, "new")
	for name, body := range map[string]string{oldName: "before\n", newName: "after"} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var output bytes.Buffer
	if code, err := compare(&output, oldName, oldName); code != 0 || err != nil || output.Len() != 0 {
		t.Fatalf("equal files returned %d, %v, output %q", code, err, output.String())
	}
	code, err := compare(&output, oldName, newName)
	want := "@@ -1 +1 @@\n-before\n+after\n\\ No newline at end of file\n"
	if code != 1 || err != nil || !strings.HasSuffix(output.String(), want) {
		t.Fatalf("different files returned %d, %v, output %q", code, err, output.String())
	}
	code, err = compare(io.Discard, oldName, filepath.Join(dir, "missing"))
	if code != 2 || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file returned %d, %v", code, err)
	}
}
