package acceptance

import (
	"os"
	"strings"
	"testing"
)

func requireLegacyReceipt(t *testing.T, path string, present bool) {
	t.Helper()
	_, got := fakeTags(t, path)[receiptTag]
	if got != present {
		t.Fatalf("legacy receipt present = %t, want %t", got, present)
	}
}

func TestUpgradeOneFullIsDocumented(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../TESTING.md")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "UPGRADE_ONE_FULL=1") {
		t.Fatal("TESTING.md does not describe how to select the one-cluster upgrade")
	}
}
