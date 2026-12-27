package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

func TestGosecRejectsNativeLoadErrors(t *testing.T) {
	t.Parallel()
	raw := []byte(`{"Golang errors":{"fixture":[{"error":"could not load package"}]},"Issues":[{"rule_id":"G306"}],"Stats":{"files":1}}`)
	if _, err := decodeGosecReport(raw, 1); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("expected an incomplete scan error, got %v", err)
	}
}

func TestGosecRejectsAReplacementFindingAtTheSameCount(t *testing.T) {
	t.Parallel()
	base, head := t.TempDir(), t.TempDir()
	old := gosecFinding{
		File: filepath.Join(base, "write.go"), Rule: "G306", Line: "10",
		Code: "9: func writeReport() {\n10: os.WriteFile(\"a\", data, 0o666)\n11: }\n",
	}
	moved := old
	moved.File = filepath.Join(head, "write.go")
	moved.Line = "20"
	moved.Code = strings.ReplaceAll(old.Code, "10:", "20:")
	replacement := moved
	replacement.Code = strings.ReplaceAll(moved.Code, `"a"`, `"b"`)
	for _, tc := range []struct {
		name    string
		finding gosecFinding
		want    int
	}{
		{name: "line shift", finding: moved, want: 0},
		{name: "different statement", finding: replacement, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			known, err := groupGosec(base, []gosecFinding{old})
			if err != nil {
				t.Fatal(err)
			}
			current, err := groupGosec(head, []gosecFinding{tc.finding})
			if err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			audit := auditSystem{stdout: &output}
			code, err := audit.compareGosec(known, current)
			if code != tc.want || (err != nil) != (tc.want != 0) {
				t.Fatalf("exit %d, want %d, error %v\n%s", code, tc.want, err, output.String())
			}
		})
	}
}
