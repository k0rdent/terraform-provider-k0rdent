package gosecpath

import (
	"os"
	"runtime"
	"testing"
)

func TestAliasPointsAtCheckoutUntilReleased(t *testing.T) {
	tree := t.TempDir()
	alias, release, err := Alias(tree)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		release()
		if alias != tree {
			t.Fatalf("scan path = %q, want %q", alias, tree)
		}
		return
	}
	if got, err := os.Readlink(alias); err != nil || got != tree {
		t.Errorf("scan path %q links to %q (%v), want %q", alias, got, err, tree)
	}
	release()
	if _, err := os.Lstat(alias); !os.IsNotExist(err) {
		t.Errorf("scan path still accessible after release: %v", err)
	}
}
