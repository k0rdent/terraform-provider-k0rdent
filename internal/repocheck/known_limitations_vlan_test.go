package repocheck

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// API v1.3.0 keeps a network's VLAN as the create sent it, so `"auto"` reads
// back as `"auto"`, and `vlan_id_resolved` reports that. The known limitations
// page mustn't promise the chosen id.
func TestKnownLimitationsDoesNotPromiseTheChosenVLAN(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(repoRoot(t), "docs", "known-limitations.md"))
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(page)), " ")
	if strings.Contains(flat, "the chosen id is in `vlan_id_resolved` afterwards") {
		t.Error("docs/known-limitations.md promises the chosen VLAN id in vlan_id_resolved")
	}
	if !strings.Contains(flat, "`\"auto\"` until it reports a number") {
		t.Error("docs/known-limitations.md doesn't say vlan_id_resolved reports \"auto\" until the platform reports a number")
	}
}
