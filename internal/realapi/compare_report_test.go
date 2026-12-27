package realapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareRequiresReport(t *testing.T) {
	t.Parallel()
	// Keep these executable fixtures in testdata. A different test can fork
	// while a newly written script still has a writable descriptor, and
	// Linux can then reject the script at exec with ETXTBSY.
	tool := compareFixture(t, "compare-ok.sh")
	failed := compareFixture(t, "compare-failure.sh")
	for _, landscape := range []string{"kind", "hardware"} {
		t.Run(landscape, func(t *testing.T) {
			dir := t.TempDir()
			report := filepath.Join(dir, "compare.txt")
			checkCompareOutput(t, dir, report, landscape, tool, true, "1 operations compared")
			checkCompareOutput(t, dir, report, landscape, failed, false, "unexpected field")
			if err := os.Rename(report, report+".saved"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(report, 0o700); err != nil {
				t.Fatal(err)
			}
			text, ok := compare(t.Context(), builtTool{path: tool}, dir, dir, landscape, landscape == "hardware")
			if ok || !strings.Contains(text, "compare.txt") || !strings.Contains(text, "1 operations compared") {
				t.Errorf("report write failed, got success=%v, output %q", ok, text)
			}
		})
	}
}

func checkCompareOutput(t *testing.T, dir, report, landscape, tool string, wantOK bool, want string) {
	t.Helper()
	text, ok := compare(t.Context(), builtTool{path: tool}, dir, dir, landscape, landscape == "hardware")
	data, err := os.ReadFile(report)
	if err != nil || ok != wantOK || !strings.Contains(text, want) || string(data) != text {
		t.Fatalf("comparison report: success=%v, want %v, output=%q, want %q, read error=%v", ok, wantOK, text, want, err)
	}
}

func compareFixture(t *testing.T, name string) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return path
}
