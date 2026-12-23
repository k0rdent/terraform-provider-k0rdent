package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCompareScorecard(t *testing.T) {
	const baseline = `{"score":7.5,"checks":[{"name":"Maintained","score":7},{"name":"SAST","score":-1}]}`
	for _, tc := range []struct{ name, result, want string }{
		{"lower overall", `{"score":7.4,"checks":[{"name":"Maintained","score":7},{"name":"SAST","score":-1}]}`, "overall score fell"},
		{"lower check", `{"score":8,"checks":[{"name":"Maintained","score":6},{"name":"SAST","score":-1}]}`, "Maintained score fell"},
		{"equal", baseline, ""},
		{"higher", `{"score":8,"checks":[{"name":"SAST","score":2},{"name":"Maintained","score":8}]}`, ""},
		{"extra check", `{"score":8,"checks":[{"name":"SAST","score":2},{"name":"Maintained","score":8},{"name":"License","score":10}]}`, ""},
		{"missing file", "", "result"},
		{"malformed JSON", `{"score":7.5`, "result"},
		{"missing overall", `{"checks":[{"name":"Maintained","score":7},{"name":"SAST","score":-1}]}`, "overall score"},
		{"missing check", `{"score":7.5,"checks":[{"name":"Maintained","score":7}]}`, "missing check SAST"},
		{"missing check score", `{"score":7.5,"checks":[{"name":"Maintained"},{"name":"SAST","score":-1}]}`, "check score"},
		{"duplicate check", `{"score":7.5,"checks":[{"name":"Maintained","score":7},{"name":"Maintained","score":9},{"name":"SAST","score":-1}]}`, "duplicate check"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testComparison(t, tc.name, baseline, tc.result, tc.want)
		})
	}
}

func TestPendingBaselineBlocksRelease(t *testing.T) {
	testComparison(t, "pending", `{"status":"pending"}`, `{"score":7.5,"checks":[{"name":"Maintained","score":7}]}`, "pending")
}

func testComparison(t *testing.T, name, baseline, result, want string) {
	t.Helper()
	dir := t.TempDir()
	baselinePath, resultPath := filepath.Join(dir, "baseline.json"), filepath.Join(dir, "result.json")
	for path, data := range map[string]string{baselinePath: baseline, resultPath: result} {
		if data != "" {
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	err := run([]string{baselinePath, resultPath})
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("%s: comparison returned %v, want %q", name, err, want)
	}
}
