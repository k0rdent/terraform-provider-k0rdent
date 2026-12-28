package realapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHardwareWalkthroughGetsTheRunsTimeLimit(t *testing.T) {
	t.Parallel()
	source, err := os.ReadFile("../../examples/walkthrough/full/main.tf")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ limit, want string }{{"5h", "5h"}, {"", "3h"}, {"90m", "3h"}} {
		dir := t.TempDir()
		path := filepath.Join(dir, "main.tf")
		if err := os.WriteFile(path, source, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := raiseTimeouts(dir, tc.limit); err != nil {
			t.Fatal(err)
		}
		raised, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, operation := range []string{"create", "update", "delete"} {
			want := operation + ` = "` + tc.want + `"`
			if got := strings.Count(string(raised), want); got != 2 {
				t.Errorf("with a limit of %q, %s stands %d times, want 2 for the cluster and the instance group", tc.limit, want, got)
			}
		}
	}
}
