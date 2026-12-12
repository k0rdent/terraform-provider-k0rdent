package formal

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const tlaToolsSHA256 = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"

const (
	violatedOrphan    = "Invariant NoOrphan is violated."
	violatedDouble    = "Invariant NoDoubleDelete is violated."
	violatedLiveness  = "Temporal properties were violated."
	modelCheckPassed  = "Model checking completed. No error has been found."
	tlcInvariantExit  = 12
	tlcLivenessExit   = 13
	createModel       = "ClusterCreate"
	destroyModel      = "ClusterDestroy"
	poolModel         = "PoolScale"
	noPlant           = `Plant = "none"`
	recoveryTransport = "RecoveryTransport = TRUE"
	persistentFailure = "PersistentFailure = FALSE"
)

// tlc is the pinned TLA+ tools jar and the Java that runs it, from
// FORMAL_TLA_JAR and JAVA_BIN, and the directory the run writes to.
type tlc struct {
	java, jar, out string
}

func TestFormalOutputIsAbsolute(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "output")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(dir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := os.Stat(sentinel); err != nil {
			t.Errorf("the test deleted a pre-existing artifact: %v", err)
		}
	})
	base, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(base, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FORMAL_OUT", relative)
	out := formalOutput(t)
	if !filepath.IsAbs(out) {
		t.Fatalf("FORMAL_OUT resolved to %q, want an absolute path", out)
	}
	if err := os.WriteFile(filepath.Join(out, "scripts.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir("../internal/provider")
	if _, err := os.ReadFile(filepath.Join(out, "scripts.json")); err != nil {
		t.Fatalf("the provider replay cannot read the output: %v", err)
	}
}

func formalOutput(t *testing.T) string {
	t.Helper()
	out := os.Getenv("FORMAL_OUT")
	if out == "" {
		out = t.TempDir()
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(abs, 0o750); err != nil {
		t.Fatal(err)
	}
	return abs
}

func newTLC(t *testing.T) tlc {
	t.Helper()
	jar := os.Getenv("FORMAL_TLA_JAR")
	if jar == "" {
		t.Skip("set FORMAL_TLA_JAR to the TLA+ tools v1.7.4 jar to check the models")
	}
	body, err := os.ReadFile(jar) //nolint:gosec // the jar the caller names, checked against its pinned digest
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(body)); got != tlaToolsSHA256 {
		t.Fatalf("%s has SHA-256 %s, want %s", jar, got, tlaToolsSHA256)
	}
	out := formalOutput(t)
	java := os.Getenv("JAVA_BIN")
	if java == "" {
		java = "java"
	}
	abs, err := filepath.Abs(jar)
	if err != nil {
		t.Fatal(err)
	}
	return tlc{java: java, jar: abs, out: out}
}

// run checks a model with one configuration and returns TLC's exit status
// and output. extra adds flags, such as a state graph dump.
func (c tlc) run(t *testing.T, name, model, config string, extra ...string) (int, string) {
	t.Helper()
	path := filepath.Join(c.out, name+".cfg")
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-XX:+UseParallelGC", "-jar", c.jar, "-workers", "1",
		"-metadir", filepath.Join(c.out, name+".states"), "-config", path}, extra...)
	cmd := exec.CommandContext(t.Context(), c.java, append(args, model+".tla")...) //nolint:gosec // the Java and jar the caller names
	output, err := cmd.CombinedOutput()
	if writeErr := os.WriteFile(filepath.Join(c.out, name+".log"), output, 0o600); writeErr != nil {
		t.Fatal(writeErr)
	}
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		return exit.ExitCode(), string(output)
	case err != nil:
		t.Fatalf("running TLC for %s: %v", name, err)
	}
	return 0, string(output)
}

func config(t *testing.T, model string) string {
	t.Helper()
	body, err := os.ReadFile(model + ".cfg")
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// createVariant is ClusterCreate's configuration with other constants, and
// NextApplyConverges as its only temporal property.
func createVariant(t *testing.T, plant, transport, persistent string) string {
	t.Helper()
	lines := strings.Split(config(t, createModel), "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "PROPERTIES ") {
			lines[i] = "PROPERTY NextApplyConverges"
		}
	}
	return strings.NewReplacer(noPlant, `Plant = "`+plant+`"`,
		recoveryTransport, "RecoveryTransport = "+transport,
		persistentFailure, "PersistentFailure = "+persistent).Replace(strings.Join(lines, "\n"))
}

func planted(t *testing.T, model, plant string) string {
	t.Helper()
	return strings.Replace(config(t, model), noPlant, `Plant = "`+plant+`"`, 1)
}

type modelCheck struct {
	name, model, config string
	exit                int
	want                string
}

// TestModels runs every planted fault and assumption control first, each of
// which TLC must reject in the named way, then checks the three models clean.
func TestModels(t *testing.T) {
	c := newTLC(t)
	for _, check := range modelChecks(t) {
		exit, output := c.run(t, check.name, check.model, check.config)
		if exit != check.exit || !strings.Contains(output, check.want) {
			t.Errorf("%s: TLC exit %d, want %d with %q. See %s", check.name, exit, check.exit, check.want,
				filepath.Join(c.out, check.name+".log"))
			continue
		}
		t.Logf("%s: %s", check.name, check.want)
	}
}

func modelChecks(t *testing.T) []modelCheck {
	t.Helper()
	return []modelCheck{
		{"orphan", createModel, createVariant(t, "orphan", "TRUE", "FALSE"), tlcInvariantExit, violatedOrphan},
		{"duplicate", createModel, createVariant(t, "duplicate", "TRUE", "FALSE"), tlcInvariantExit, "Invariant NoDuplicate is violated."},
		{"convergence", createModel, createVariant(t, "convergence", "TRUE", "FALSE"), tlcLivenessExit, violatedLiveness},
		{"skip-confirm-uid", createModel, createVariant(t, "skip-confirm-uid", "TRUE", "FALSE"), tlcInvariantExit, "Invariant ConfirmedSameUID is violated."},
		{"persistent-failure", createModel, createVariant(t, "none", "TRUE", "TRUE"), tlcLivenessExit, violatedLiveness},
		{"transport-outage", createModel, createVariant(t, "none", "FALSE", "FALSE"), tlcLivenessExit, violatedLiveness},
		{"ClusterDestroy-orphan", destroyModel, planted(t, destroyModel, "orphan"), tlcInvariantExit, violatedOrphan},
		{"ClusterDestroy-double-delete", destroyModel, planted(t, destroyModel, "double-delete"), tlcInvariantExit, violatedDouble},
		{"ClusterDestroy-convergence", destroyModel, planted(t, destroyModel, "convergence"), tlcLivenessExit, violatedLiveness},
		{"ClusterDestroy-skip-uid-check", destroyModel, planted(t, destroyModel, "skip-uid-check"), tlcInvariantExit, "Invariant NoForeignDelete is violated."},
		{"ClusterDestroy-id-reuse-in-flight", destroyModel, planted(t, destroyModel, "id-reuse-in-flight"), tlcInvariantExit, "Invariant NoForeignDelete is violated."},
		{"PoolScale-orphan", poolModel, planted(t, poolModel, "orphan"), tlcInvariantExit, violatedOrphan},
		{"PoolScale-double-delete", poolModel, planted(t, poolModel, "double-delete"), tlcInvariantExit, violatedDouble},
		{"PoolScale-convergence", poolModel, planted(t, poolModel, "convergence"), tlcLivenessExit, violatedLiveness},
		{"PoolScale-skip-guard", poolModel, planted(t, poolModel, "skip-guard"), tlcInvariantExit, "Invariant GuardBeforeWrites is violated."},
		{"PoolScale-skip-replacement", poolModel, planted(t, poolModel, "skip-replacement"), tlcInvariantExit, "Invariant ScaleOnlyGrows is violated."},
		{"PoolScale-no-durable-replacement", poolModel,
			strings.Replace(config(t, poolModel), "DurableReplacement = TRUE", "DurableReplacement = FALSE", 1), tlcInvariantExit, violatedOrphan},
		{createModel, createModel, config(t, createModel), 0, modelCheckPassed},
		{destroyModel, destroyModel, config(t, destroyModel), 0, modelCheckPassed},
		{poolModel, poolModel, config(t, poolModel), 0, modelCheckPassed},
	}
}
