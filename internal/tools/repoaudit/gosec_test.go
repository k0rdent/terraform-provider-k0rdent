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
	raw := []byte(`{"Golang errors":{"a.go":[{"error":"could not load package"},{"error":"later error"}],"b.go":[{"error":"missing type"}],"empty.go":[]},"Issues":[{"rule_id":"G306"}],"Stats":{"files":1}}`)
	const want = "native report is incomplete (1 files, 3 error groups)\na.go: could not load package\nb.go: missing type\nempty.go: no error details"
	if _, err := decodeGosecReport(raw, 1); err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestProviderGosecReportsSuppressionReasonsAndRejectsFindings(t *testing.T) {
	t.Parallel()
	const suppressed = `{"rule_id":"G101","file":"/provider/main.go","line":"7","code":"7: const pattern = \"example\"","suppressions":[{"kind":"inSource","justification":"Validation pattern."}]}`
	const finding = `{"rule_id":"G101","file":"/provider/main.go","line":"8","code":"8: const password = \"test\"","details":"Potential hardcoded credentials"}`
	for _, tc := range []struct {
		name, issues, want string
		scannerExit, exit  int
	}{
		{"green", suppressed, "0 unsuppressed, 1 suppressed", 0, 0},
		{"red", suppressed + "," + finding, "main.go:8: G101 Potential hardcoded credentials", 1, 1},
		{"external", strings.Replace(suppressed, "inSource", "external", 1), "invalid suppression (external)", 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			audit := auditSystem{root: "/provider", stdout: &stdout}
			report := []byte(`{"Golang errors":{},"Issues":[` + tc.issues + `],"Stats":{"files":1}}`)
			findings, err := decodeGosecReport(report, tc.scannerExit)
			if err != nil {
				t.Fatal(err)
			}
			code, err := audit.checkProviderGosec(findings)
			if code != tc.exit || (code != 0) != (err != nil) {
				t.Fatalf("exit %d, error %v, want exit %d", code, err, tc.exit)
			}
			if out := stdout.String(); !strings.Contains(out, tc.want) || !strings.Contains(out, "Validation pattern.") {
				t.Fatalf("missing %q or the suppression reason in:\n%s", tc.want, out)
			}
		})
	}
}

func TestGosecStopsRecheckingWhenTheBaseFindingAppears(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	binary, counter := fakeGosecScanner(t, base, current, 9)
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(installedAudit{name: gosecAudit, path: binary}, auditSystem{root: base})
	if code != 0 || err != nil {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, counter, 9)
	want := "gosec: checking the base again for intermittent findings\ngosec: 4 base rechecks\n"
	if stderr.String() != want {
		t.Fatalf("stderr %q, want %q", stderr.String(), want)
	}
}

func TestGosecFailsAfterAllBaseRechecks(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	binary, counter := fakeGosecScanner(t, base, current, 0)
	currentCounter := counter + "-current"
	if err := os.WriteFile(currentCounter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_CURRENT_COUNTER", currentCounter)
	t.Setenv("GOSEC_TEST_CURRENT_ONCE", "1")
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(installedAudit{name: gosecAudit, path: binary}, auditSystem{root: base})
	if code != 1 || err == nil || err.Error() != "new native gosec findings" {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, counter, 19)
	want := "gosec: checking the base again for intermittent findings\ngosec: 14 base rechecks\n"
	if stderr.String() != want {
		t.Fatalf("stderr %q, want %q", stderr.String(), want)
	}
}

func TestGosecHeadFindingAfterTwoScans(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	directory := t.TempDir()
	counter := filepath.Join(directory, "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_BASE", base)
	t.Setenv("GOSEC_TEST_CURRENT", current)
	t.Setenv("GOSEC_TEST_COUNTER", counter)
	currentCounter := filepath.Join(directory, "current-calls")
	if err := os.WriteFile(currentCounter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_CURRENT_COUNTER", currentCounter)
	binary := filepath.Join(directory, "gosec")
	script := `#!/bin/sh
set -eu
count=$(cat "$GOSEC_TEST_COUNTER")
count=$((count + 1))
printf '%d\n' "$count" > "$GOSEC_TEST_COUNTER"
if [ "$PWD" -ef "$GOSEC_TEST_CURRENT" ]; then
	current=$(cat "$GOSEC_TEST_CURRENT_COUNTER")
	current=$((current + 1))
	printf '%d\n' "$current" > "$GOSEC_TEST_CURRENT_COUNTER"
	if [ "$current" -eq 3 ]; then
		printf '{"Golang errors":{},"Issues":[{"rule_id":"G702","File":"%s/main.go","Line":"128","Code":"128: os.ReadFile(path)","Severity":"HIGH","Confidence":"HIGH","Details":"potential file inclusion"}],"Stats":{"files":1}}\n' "$PWD"
		exit 1
	fi
fi
printf '{"Golang errors":{},"Issues":[],"Stats":{"files":1}}\n'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(installedAudit{name: gosecAudit, path: binary}, auditSystem{root: base})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "new native gosec findings") {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, counter, 19)
}

func TestGosecHeadFindingOnFifthScan(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	directory := t.TempDir()
	counter := filepath.Join(directory, "calls")
	if err := os.WriteFile(counter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_BASE", base)
	t.Setenv("GOSEC_TEST_CURRENT", current)
	t.Setenv("GOSEC_TEST_COUNTER", counter)
	currentCounter := filepath.Join(directory, "current-calls")
	if err := os.WriteFile(currentCounter, []byte("0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOSEC_TEST_CURRENT_COUNTER", currentCounter)
	binary := filepath.Join(directory, "gosec")
	script := `#!/bin/sh
set -eu
count=$(cat "$GOSEC_TEST_COUNTER")
count=$((count + 1))
printf '%d\n' "$count" > "$GOSEC_TEST_COUNTER"
if [ "$PWD" -ef "$GOSEC_TEST_CURRENT" ]; then
	current=$(cat "$GOSEC_TEST_CURRENT_COUNTER")
	current=$((current + 1))
	printf '%d\n' "$current" > "$GOSEC_TEST_CURRENT_COUNTER"
	if [ "$current" -eq 5 ]; then
		printf '{"Golang errors":{},"Issues":[{"rule_id":"G702","File":"%s/main.go","Line":"128","Code":"128: os.ReadFile(path)","Severity":"HIGH","Confidence":"HIGH","Details":"potential file inclusion"}],"Stats":{"files":1}}\n' "$PWD"
		exit 1
	fi
fi
printf '{"Golang errors":{},"Issues":[],"Stats":{"files":1}}\n'
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(installedAudit{name: gosecAudit, path: binary}, auditSystem{root: base})
	if code != 1 || err == nil || !strings.Contains(err.Error(), "new native gosec findings") {
		t.Fatalf("exit %d, error %v\n%s", code, err, stdout.String())
	}
	assertGosecCalls(t, currentCounter, 5)
	assertGosecCalls(t, counter, 21)
	t.Logf("gate exit=%d after 5 current scans: %s", code, err)
}

func TestReviewGosecCompletesCurrentObservationBudgetBeforeClean(t *testing.T) {
	base, current := t.TempDir(), t.TempDir()
	directory := t.TempDir()
	baseCounter, currentCounter := filepath.Join(directory, "base-calls"), filepath.Join(directory, "current-calls")
	for _, path := range []string{baseCounter, currentCounter} {
		if err := os.WriteFile(path, []byte("0\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GOSEC_TEST_BASE", base)
	t.Setenv("GOSEC_TEST_CURRENT", current)
	t.Setenv("GOSEC_TEST_BASE_COUNTER", baseCounter)
	t.Setenv("GOSEC_TEST_CURRENT_COUNTER", currentCounter)
	binary := filepath.Join(directory, "gosec")
	script := `#!/bin/sh
set -eu
shared="{\"rule_id\":\"G101\",\"File\":\"$PWD/shared.go\",\"Line\":\"1\",\"Code\":\"1: shared\",\"Severity\":\"HIGH\",\"Confidence\":\"HIGH\",\"Details\":\"shared\"}"
added="{\"rule_id\":\"G102\",\"File\":\"$PWD/added.go\",\"Line\":\"2\",\"Code\":\"2: added\",\"Severity\":\"HIGH\",\"Confidence\":\"HIGH\",\"Details\":\"added\"}"
other="{\"rule_id\":\"G103\",\"File\":\"$PWD/other.go\",\"Line\":\"3\",\"Code\":\"3: other\",\"Severity\":\"HIGH\",\"Confidence\":\"HIGH\",\"Details\":\"other\"}"
if [ "$PWD" -ef "$GOSEC_TEST_CURRENT" ]; then
	count=$(cat "$GOSEC_TEST_CURRENT_COUNTER")
	count=$((count + 1))
	printf '%d\n' "$count" > "$GOSEC_TEST_CURRENT_COUNTER"
else
	count=$(cat "$GOSEC_TEST_BASE_COUNTER")
	count=$((count + 1))
	printf '%d\n' "$count" > "$GOSEC_TEST_BASE_COUNTER"
fi
issues="[$shared]"
if [ "$PWD" -ef "$GOSEC_TEST_CURRENT" ]; then
	if [ "$count" -ge 1 ]; then issues="[$shared,$added]"; fi
	if [ "$count" -ge 3 ]; then issues="[$shared,$added,$other]"; fi
else
	if [ "$count" -ge 3 ]; then issues="[$shared,$added]"; fi
	if [ "$count" -ge 4 ]; then issues="[$shared,$added,$other]"; fi
fi
printf '{"Golang errors":{},"Issues":%s,"Stats":{"files":1}}\n' "$issues"
exit 1
`
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	audit := auditSystem{root: current, stdout: &stdout, stderr: &stderr}
	code, err := audit.gosecWithBinary(installedAudit{name: gosecAudit, path: binary}, auditSystem{root: base})
	if code != 0 || err != nil {
		t.Fatalf("exit=%d, error=%v\n%s", code, err, &stdout)
	}
	assertGosecCalls(t, currentCounter, 3)
	assertGosecCalls(t, baseCounter, 4)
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
if [ "$PWD" -ef "$GOSEC_TEST_CURRENT" ]; then
	if [ "${GOSEC_TEST_CURRENT_ONCE:-}" = 1 ]; then
		current=$(cat "$GOSEC_TEST_CURRENT_COUNTER")
		current=$((current + 1))
		printf '%d\n' "$current" > "$GOSEC_TEST_CURRENT_COUNTER"
		if [ "$current" -eq 1 ]; then
			found=true
		fi
	else
		found=true
	fi
elif [ "$PWD" -ef "$GOSEC_TEST_BASE" ] && [ "$count" -eq "$GOSEC_TEST_BASE_FINDING_CALL" ]; then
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
