//go:build windows

package realapi

import (
	"strings"
	"testing"
)

func TestWindowsDirectoryOwnershipIsExplicitlyUnsupported(t *testing.T) {
	err := checkDirectoryOwnership("run", nil)
	if err == nil || !strings.Contains(err.Error(), "not supported on Windows") {
		t.Fatalf("Windows ownership check returned %v, want an explicit unsupported-platform error", err)
	}
}
