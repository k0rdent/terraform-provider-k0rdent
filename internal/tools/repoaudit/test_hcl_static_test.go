package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestStaticHCLRejectsParseAndFormatFindings(t *testing.T) {
	t.Parallel()
	const summary = "fixture.go: 10 lines & 0/1 blocks need formatting.\n"
	const diagnostic = "failed to parse hcl: an unrendered interpolation"
	const log = "time=\"now\" level=error msg=\"block 1 @ fixture.go:2 failed to process with: " + diagnostic + "\"\n"
	for _, tc := range []struct {
		name, raw, want string
	}{
		{"plain parse error", summary + log, "parse: fixture.go:2"},
		{"new format", summary + "fixture.go:4\n", "format: fixture.go:4"},
		{"removed block", strings.Replace(summary, "0/1", "0/0", 1), ""},
		{"missing file", "", "terrafmt file census differs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			a := auditSystem{stdout: &out}
			code, err := a.checkStaticHCL(tc.raw, []string{"fixture.go"})
			if tc.want == "" {
				if code != 0 || err != nil {
					t.Fatalf("scan = %d, %v; output: %s", code, err, &out)
				}
				return
			}
			if code != 1 || err == nil || !strings.Contains(out.String()+err.Error(), tc.want) {
				t.Fatalf("scan = %d, %v; want %q; output: %s", code, err, tc.want, &out)
			}
		})
	}
}
