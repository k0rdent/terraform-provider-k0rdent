package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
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

func TestGosecStopsRecheckingWhenTheBaseFindingAppears(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	binary, counter := fakeGosecScanner(t, base, current, 9)
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(binary, auditSystem{root: base})
	if code != 0 || err != nil {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, counter, 9)
	want := "gosec: checking the base again for intermittent findings\ngosec: 5 base rechecks\n"
	if stderr.String() != want {
		t.Fatalf("stderr %q, want %q", stderr.String(), want)
	}
}

func TestGosecFailsAfterAllBaseRechecks(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	binary, counter := fakeGosecScanner(t, base, current, 0)
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(binary, auditSystem{root: base})
	if code != 1 || err == nil || err.Error() != "new native gosec findings" {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, counter, 18)
	want := "gosec: checking the base again for intermittent findings\ngosec: 14 base rechecks\n"
	if stderr.String() != want {
		t.Fatalf("stderr %q, want %q", stderr.String(), want)
	}
}

func fakeGosecScanner(t *testing.T, base, current string, baseFindingCall int) (string, string) {
	t.Helper()
	directory := t.TempDir()
	counter := filepath.Join(directory, "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_BASE", base)
	t.Setenv("GOSEC_TEST_CURRENT", current)
	t.Setenv("GOSEC_TEST_COUNTER", counter)
	t.Setenv("GOSEC_TEST_BASE_FINDING_CALL", strconv.Itoa(baseFindingCall))
	binary := filepath.Join(directory, "gosec")
	script := `#!/bin/sh
set -eu
count=$(cat "$GOSEC_TEST_COUNTER")
count=$((count + 1))
printf '%d\n' "$count" > "$GOSEC_TEST_COUNTER"
found=false
if [ "$PWD" = "$GOSEC_TEST_CURRENT" ]; then
	found=true
elif [ "$PWD" = "$GOSEC_TEST_BASE" ] && [ "$count" -eq "$GOSEC_TEST_BASE_FINDING_CALL" ]; then
	found=true
fi
if [ "$found" = true ]; then
	printf '{"Golang errors":{},"Issues":[{"rule_id":"G702","File":"%s/main.go","Line":"128","Code":"128: os.ReadFile(path)","Severity":"HIGH","Confidence":"HIGH","Details":"potential file inclusion"}],"Stats":{"files":1}}\n' "$PWD"
	exit 1
fi
printf '{"Golang errors":{},"Issues":[],"Stats":{"files":1}}\n'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return binary, counter
}

func assertGosecCalls(t *testing.T, counter string, want int) {
	t.Helper()
	raw, err := os.ReadFile(counter)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != strconv.Itoa(want) {
		t.Fatalf("scanner called %s times, want %d", got, want)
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
