package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// passingLog is go test -v output of the whole parent test, shaped like a
// real run, trimmed to the five cases and one other case.
const passingLog = `=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject
=== CONT  TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject
=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/no-token/replace
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/no-token/replace
=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/dependent-fails
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/dependent-fails
=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint
=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/dependent-fails
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/dependent-fails
=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint
=== PAUSE TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint
=== CONT  TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/dependent-fails
    cbd_replacement_unix_test.go:141: CBD181 cluster token=true mode=dependent-fails: exit=0 deletes=[] outcome="adopted"
    test.go:1: CBD empty plan TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/interrupted-claim
    test.go:1: CBD empty plan TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/dependent-fails
    test.go:1: CBD empty plan TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint
    test.go:1: CBD empty plan TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/dependent-fails
    test.go:1: CBD empty plan TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/interrupted-claim (0.00s)
--- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject (0.00s)
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint (5.71s)
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/no-token/replace (3.10s)
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint (6.02s)
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/dependent-fails (6.20s)
    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/dependent-fails (6.41s)
PASS
ok  	github.com/k0rdent/terraform-provider-k0rdent/internal/acceptance	8.113s
`

const (
	parentPassLine    = "--- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject (0.00s)\n"
	clusterSIGINTPass = "    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint (6.02s)\n"
	networkSIGINTPass = "    --- PASS: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint (5.71s)\n"
)

func TestCheckerPassesTheFiveCases(t *testing.T) {
	stdout, stderr, code := runOn(t, passingLog)
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, stderr)
	}
	if want := "cbdgate: 5 of 5 CBD recovery cases passed\n"; stdout != want {
		t.Fatalf("stdout %q, want %q", stdout, want)
	}
}

func TestCheckerRefusesAnythingButTheFiveCasesPassing(t *testing.T) {
	tests := []struct {
		name, log, want string
	}{
		{"no output", "", "cluster/fixed-token/dependent-fails didn't pass"},
		{"a -run that matches nothing", "testing: warning: no tests to run\nPASS\nok  \tgithub.com/k0rdent/terraform-provider-k0rdent/internal/acceptance\t0.020s [no tests to run]\n",
			"KeepsTheObject passed 0 times, want once"},
		{"the parent alone", parentPassLine + "PASS\n", "cluster/fixed-token/sigint didn't pass"},
		{"no parent pass", strings.Replace(passingLog, parentPassLine, "", 1), "KeepsTheObject passed 0 times, want once"},
		{"the parent twice", passingLog + parentPassLine, "KeepsTheObject passed 2 times, want once"},
		{"one case missing", strings.Replace(passingLog, clusterSIGINTPass, "", 1), "cluster/fixed-token/sigint didn't pass"},
		{"one case skipped", strings.Replace(passingLog, clusterSIGINTPass, strings.Replace(clusterSIGINTPass, "PASS", "SKIP", 1), 1),
			"a test reported SKIP: --- SKIP: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint"},
		{"one case failed", strings.Replace(passingLog, clusterSIGINTPass, strings.Replace(clusterSIGINTPass, "PASS", "FAIL", 1), 1),
			"a test reported FAIL: --- FAIL: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint"},
		{"another case failed", passingLog + "    --- FAIL: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/no-token/sigint (0.00s)\n", "a test reported FAIL"},
		{"a failure beside five passes", passingLog + "--- FAIL: TestSomethingElse (0.00s)\n", "a test reported FAIL: --- FAIL: TestSomethingElse"},
		{"a skip beside five passes", passingLog + "    --- SKIP: TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/no-token/sigint (0.00s)\n", "a test reported SKIP"},
		{"a failure run into other output", passingLog + "some log output--- FAIL: TestSomethingElse (0.00s)\n", "a test reported FAIL"},
		{"a case passed twice", passingLog + networkSIGINTPass, "network/fixed-token/sigint passed 2 times"},
		{"a renamed case", passingLog + strings.Replace(clusterSIGINTPass, "sigint (", "sigint#01 (", 1),
			"TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint#01 ran"},
		{"a renamed case that only started", passingLog + "=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/network/fixed-token/sigint#02\n",
			"network/fixed-token/sigint#02 ran"},
		{"a renamed case run into other output", passingLog + "provider says hi=== RUN   TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject/cluster/fixed-token/sigint#01\n",
			"cluster/fixed-token/sigint#01 ran"},
		{"another test passed", passingLog + "--- PASS: TestAccProvider (0.00s)\n", "TestAccProvider passed, and it isn't part of TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject"},
		{"a case with a longer name", strings.Replace(passingLog, "fixed-token/sigint (6.02s)", "fixed-token/sigint/again (6.02s)", 1), "cluster/fixed-token/sigint didn't pass"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stdout, stderr, code := runOn(t, tt.log)
			if code != 1 {
				t.Fatalf("exit %d, want 1:\n%s", code, stderr)
			}
			if stdout != "" {
				t.Fatalf("stdout %q, want nothing", stdout)
			}
			if !strings.Contains(stderr, tt.want) {
				t.Fatalf("stderr doesn't say %q:\n%s", tt.want, stderr)
			}
		})
	}
}

// TestAnEarlierSubtestWithACaseNameFailsTheGate runs a real go test. The
// parent runs a passing twin of a case first, so Go renames the real case,
// which is broken, to name#01. The release runs the whole parent, so the
// renamed case runs and the gate fails. Without the twin, the same test with
// the case working passes.
func TestAnEarlierSubtestWithACaseNameFailsTheGate(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/cbdgatetwin\n\ngo 1.22\n",
		"twin_test.go": `package twin

import (
	"os"
	"testing"
)

func TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject(t *testing.T) {
	if os.Getenv("CBDGATE_TWIN") != "" {
		t.Run("cluster/fixed-token/sigint", func(t *testing.T) {})
	}
	for _, name := range []string{"cluster/fixed-token/interrupted-claim","cluster/no-token/replace", "cluster/fixed-token/dependent-fails", "cluster/fixed-token/sigint",
		"network/fixed-token/dependent-fails", "network/fixed-token/sigint"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
 t.Log("CBD empty plan",t.Name())
			if name == "cluster/fixed-token/sigint" && os.Getenv("CBDGATE_TWIN") != "" {
				t.Fatal("the replacement sent DELETE to the held object")
			}
		})
	}
}
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	goTest := func(twin string) string {
		cmd := exec.Command("go", "test", "-run", "^"+cbdRecoveryTest+"$", "-v", "-count=1", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CBDGATE_TWIN="+twin, "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local")
		out, err := cmd.CombinedOutput()
		if _, exited := err.(*exec.ExitError); err != nil && !exited {
			t.Fatalf("go test: %v\n%s", err, out)
		}
		return string(out)
	}

	if _, stderr, code := runOn(t, goTest("")); code != 0 {
		t.Fatalf("without the twin, exit %d, want 0:\n%s", code, stderr)
	}
	out := goTest("1")
	if !strings.Contains(out, cbdRecoveryTest+"/cluster/fixed-token/sigint#01") {
		t.Fatalf("go test didn't rename the real case:\n%s", out)
	}
	_, stderr, code := runOn(t, out)
	if code != 1 || !strings.Contains(stderr, "cluster/fixed-token/sigint#01 ran") {
		t.Fatalf("with the twin, exit %d, want 1 naming the renamed case:\n%s", code, stderr)
	}
}

func TestCheckerReadsTheArtifactItsUploadReported(t *testing.T) {
	good := zipOf(t, map[string]string{"cbd-recovery-terraform.log": passingLog})
	digest := sha256Of(good)
	if stdout, stderr, code := runArtifact(t, good, digest); code != 0 || stdout != "cbdgate: 5 of 5 CBD recovery cases passed\n" {
		t.Fatalf("exit %d, stdout %q, want 0:\n%s", code, stdout, stderr)
	}
	if _, stderr, code := runArtifact(t, good, "sha256:"+digest); code != 0 {
		t.Fatalf("a sha256: prefix: exit %d, want 0:\n%s", code, stderr)
	}

	failing := zipOf(t, map[string]string{"cbd-recovery-terraform.log": strings.Replace(passingLog, clusterSIGINTPass, "", 1)})
	twoFiles := zipOf(t, map[string]string{"a.log": passingLog, "b.log": passingLog})
	noFiles := zipOf(t, map[string]string{})
	tests := []struct {
		name, digest, want string
		zip                []byte
	}{
		{"another artifact's digest", sha256Of(failing), "and its upload reported", good},
		{"no digest", "", "isn't a sha256 in hex", good},
		{"a digest that isn't hex", strings.Repeat("z", 64), "isn't a sha256 in hex", good},
		{"a short digest", digest[:63], "isn't a sha256 in hex", good},
		{"a failing log", sha256Of(failing), "cluster/fixed-token/sigint didn't pass", failing},
		{"not a zip", sha256Of([]byte(passingLog)), "isn't a zip", []byte(passingLog)},
		{"two files", sha256Of(twoFiles), "must hold one log file", twoFiles},
		{"no files", sha256Of(noFiles), "must hold one log file", noFiles},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, stderr, code := runArtifact(t, tt.zip, tt.digest)
			if code != 1 || !strings.Contains(stderr, tt.want) {
				t.Fatalf("exit %d, want 1 saying %q:\n%s", code, tt.want, stderr)
			}
		})
	}
}

func TestCheckerUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	for _, args := range [][]string{nil, {"a", "b", "c"}} {
		if code := run(args, &stdout, &stderr); code != 2 {
			t.Fatalf("run(%q) exit %d, want 2", args, code)
		}
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage: cbdgate GO_TEST_V_LOG\n       cbdgate ARTIFACT_ZIP SHA256") {
		t.Fatalf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
	stderr.Reset()
	if code := run([]string{filepath.Join(t.TempDir(), "missing.log")}, &stdout, &stderr); code != 1 {
		t.Fatalf("a missing log exits %d, want 1", code)
	}
}

// The release workflow builds the checker from main beside nothing else, so
// it stays standard library only.
func TestCheckerDependencyClosure(t *testing.T) {
	const format = `{{if not .Standard}}{{.ImportPath}}{{end}}`
	out, err := exec.Command("go", "list", "-deps", "-f", format, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go list -deps: %v\n%s", err, out)
	}
	if deps := strings.TrimSpace(string(out)); deps != "github.com/k0rdent/terraform-provider-k0rdent/internal/tools/release/cbdgate" {
		t.Fatalf("the checker gained dependencies outside the standard library:\n%s", deps)
	}
}

func runOn(t *testing.T, log string) (string, string, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "go-test.log")
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{path}, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

func runArtifact(t *testing.T, raw []byte, digest string) (string, string, int) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "artifact.zip")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{path, digest}, &stdout, &stderr)
	return stdout.String(), stderr.String(), code
}

func zipOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range files {
		f, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sha256Of(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func TestReleaseRequiresInterruptedClaimAndEmptyPlans(t *testing.T) {
	for _, log := range []string{strings.ReplaceAll(passingLog, "cluster/fixed-token/interrupted-claim", "cluster/fixed-token/other"), strings.ReplaceAll(passingLog, "CBD empty plan", "unverified")} {
		if _, _, code := runOn(t, log); code == 0 {
			t.Error("gate accepted incomplete recovery evidence")
		}
	}
}
