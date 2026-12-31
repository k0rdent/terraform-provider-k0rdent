package realapi

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestMissingReleaseHistoryReportsMissingHardwareCoverage(t *testing.T) {
	tree := t.TempDir()
	bin := t.TempDir()
	stub(t, bin, "git", "exit 3")
	t.Setenv("PATH", bin)
	write(t, filepath.Join(tree, "CHANGELOG.md"), "# Changelog\n\n## 0.2.0 (December 31, 2026)\n")
	write(t, filepath.Join(tree, hwRecordFile), `{"code":"old"}`)
	for _, required := range []bool{false, true} {
		var report bytes.Buffer
		err := reportRemainingCoverage(tree, []string{"example coverage"}, "new", "v1.3.3", required, newOutput(&report, io.Discard).msg)
		missing := "kind only, no hardware for: example coverage"
		if required && (err == nil || err.Error() != missing) || !required && (err != nil || !strings.Contains(report.String(), missing)) {
			t.Errorf("hardware required = %t: report %q, error %v", required, report.String(), err)
		}
		if !strings.Contains(report.String(), "list the earlier releases") {
			t.Errorf("failed check of release history was not reported: %q", report.String())
		}
	}
}
