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
	violatedOrphan       = "Invariant NoOrphan is violated."
	violatedDouble       = "Invariant NoDoubleDelete is violated."
	violatedOneAddress   = "Invariant OneAddressPerObject is violated."
	violatedAdoption     = "Invariant NoForeignAdoption is violated."
	violatedLiveRun      = "Invariant NoLiveRunRemoved is violated."
	violatedUniqueTokens = "Invariant UniqueTokensNotRefused is violated."
	violatedLiveness     = "Temporal properties were violated."
	modelCheckPassed     = "Model checking completed. No error has been found."
	tlcInvariantExit     = 12
	tlcLivenessExit      = 13
	createModel          = "ClusterCreate"
	destroyModel         = "ClusterDestroy"
	poolModel            = "PoolScale"
	reservationModel     = "CreateReservation"
	noPlant              = `Plant = "none"`
	recoveryTransport    = "RecoveryTransport = TRUE"
	persistentFailure    = "PersistentFailure = FALSE"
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
	body, err := os.ReadFile(jar)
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
	tmp := filepath.Join(c.out, name+".tmp")
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-XX:+UseParallelGC", "-Djava.io.tmpdir=" + tmp, "-jar", c.jar, "-workers", "1",
		"-metadir", filepath.Join(c.out, name+".states"), "-config", path}, extra...)
	cmd := exec.CommandContext(t.Context(), c.java, append(args, model+".tla")...)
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

// reservationVariant is CreateReservation's configuration with one property,
// a planted fault, and one condition set to another value.
func reservationVariant(t *testing.T, plant, property, condition, value string) string {
	t.Helper()
	kept := make([]string, 0, 16)
	for line := range strings.SplitSeq(config(t, reservationModel), "\n") {
		if name, _, ok := strings.Cut(strings.TrimSpace(line), " = "); ok && name == condition {
			line = "  " + condition + " = " + value
		}
		if !strings.HasPrefix(line, "INVARIANTS ") && !strings.HasPrefix(line, "PROPERTY ") {
			kept = append(kept, line)
		}
	}
	return strings.Replace(strings.Join(kept, "\n"), noPlant, `Plant = "`+plant+`"`, 1) + property + "\n"
}

type modelCheck struct {
	name, model, config string
	exit                int
	want                string
}

// TestModels runs every planted fault and assumption control first, each of
// which TLC must reject in the named way, then checks the four models clean.
func TestModels(t *testing.T) {
	c := newTLC(t)
	for _, check := range modelChecks(t) {
		exit, output := c.run(t, check.name, check.model, check.config)
		// TLC phrases violations found during initialization differently.
		verdict := strings.ReplaceAll(output, " is violated by the initial state:", " is violated.")
		if exit != check.exit || !strings.Contains(verdict, check.want) {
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
		{"skip-early-guard", createModel, planted(t, createModel, "skip-early-guard"), tlcInvariantExit, "Invariant AdoptionProtection is violated."},
		{"skip-confirm-uid", createModel, createVariant(t, "skip-confirm-uid", "TRUE", "FALSE"), tlcInvariantExit, "Invariant ConfirmedSameUID is violated."},
		{"hold-untransferred", createModel, createVariant(t, "hold-untransferred", "TRUE", "FALSE"), tlcInvariantExit, "Invariant RejectedReadbackOwnership is violated."},
		{"keep-admitted-after-rejection", createModel, planted(t, createModel, "keep-admitted-after-rejection"), tlcInvariantExit, "Invariant RejectedReadbackOwnership is violated."},
		{"keep-foreign-readback", createModel, planted(t, createModel, "keep-foreign-readback"), tlcInvariantExit, "Invariant InterruptedReadbackOwnership is violated."},
		{"keep-answered-refusal", createModel, planted(t, createModel, "keep-answered-refusal"), tlcInvariantExit, "Invariant InterruptedReadbackOwnership is violated."},
		{"retry-pools-differ", createModel, planted(t, createModel, "retry-pools-differ"), tlcInvariantExit, "Invariant DurableRetryClaims is violated."},
		{"tainted-drops-uid", createModel, planted(t, createModel, "tainted-drops-uid"), tlcInvariantExit, "Invariant TaintedReplacementOwnership is violated."},
		{"destroy-any-uid", createModel, planted(t, createModel, "destroy-any-uid"), tlcLivenessExit, "Action property TaintedDeleteUsesHeldUID is violated."},
		{"ClusterCreate-skip-catalog", createModel, strings.Replace(planted(t, createModel, "skip-catalog"), "AdoptionProtection ", "", 1),
			tlcInvariantExit, "Invariant CatalogRefusalStopsApply is violated."},
		{"drop-refused-token", createModel, planted(t, createModel, "drop-refused-token"), tlcInvariantExit, violatedOrphan},
		{"drop-refused-receipt", createModel, planted(t, createModel, "drop-refused-receipt"), tlcInvariantExit, violatedOrphan},
		{"refuse-matching-pools", createModel, strings.Replace(createVariant(t, "refuse-matching-pools", "TRUE", "FALSE"),
			"PROPERTY NextApplyConverges", "PROPERTY PoolRefusalRecovers", 1), tlcLivenessExit, violatedLiveness},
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
		{"PoolScale-trust-carried", poolModel, planted(t, poolModel, "trust-carried"), tlcInvariantExit, "Invariant GuardBeforeWrites is violated."},
		{"PoolScale-early-metadata", poolModel, planted(t, poolModel, "early-metadata"), tlcInvariantExit, "Invariant GuardBeforeWrites is violated."},
		{"PoolScale-skip-warning", poolModel, planted(t, poolModel, "skip-warning"), tlcInvariantExit, "Invariant PlanWarning is violated."},
		{"PoolScale-warn-as-zero", poolModel, planted(t, poolModel, "warn-as-zero"), tlcInvariantExit, "Invariant PlanWarning is violated."},
		{"PoolScale-write-adoption", poolModel, planted(t, poolModel, "write-adoption"), tlcInvariantExit, "Invariant AdoptionWithoutWrites is violated."},
		{"PoolScale-trust-omission", poolModel, planted(t, poolModel, "trust-omission"), tlcInvariantExit, "Invariant GuardBeforeWrites is violated."},
		{"PoolScale-trust-preflight", poolModel, planted(t, poolModel, "trust-preflight"), tlcInvariantExit, "Invariant NoWriteAfterCountLoss is violated."},
		{"PoolScale-ignore-direction", poolModel, planted(t, poolModel, "ignore-direction"), tlcInvariantExit, "Invariant NoWriteAfterReversal is violated."},
		{"PoolScale-credit-foreign-short", poolModel, planted(t, poolModel, "credit-foreign-short"), tlcInvariantExit, "Invariant NoWriteAfterForeignShort is violated."},
		{"PoolScale-skip-replacement", poolModel, planted(t, poolModel, "skip-replacement"), tlcInvariantExit, "Invariant ScaleOnlyGrows is violated."},
		{"PoolScale-skip-catalog", poolModel, planted(t, poolModel, "skip-catalog"), tlcInvariantExit, "Invariant NoWriteAfterCatalogRefusal is violated."},
		{"PoolScale-keep-unanswered", poolModel, planted(t, poolModel, "keep-unanswered"), tlcInvariantExit, "Invariant KeptReplacementAnswered is violated."},
		{"PoolScale-no-durable-replacement", poolModel,
			strings.Replace(config(t, poolModel), "DurableReplacement = TRUE", "DurableReplacement = FALSE", 1), tlcInvariantExit, violatedOrphan},
		// Planted faults, one or more for each property.
		{"CreateReservation-fresh-id", reservationModel, reservationVariant(t, "fresh-id", "INVARIANT OneObjectPerAddress", "", ""), tlcInvariantExit, "Invariant OneObjectPerAddress is violated."},
		{"CreateReservation-no-slots", reservationModel, reservationVariant(t, "no-slots", "INVARIANT OneAddressPerObject", "", ""), tlcInvariantExit, violatedOneAddress},
		{"CreateReservation-adopt-any", reservationModel, reservationVariant(t, "adopt-any", "INVARIANT NoForeignAdoption", "", ""), tlcInvariantExit, violatedAdoption},
		{"CreateReservation-quiet-import", reservationModel, reservationVariant(t, "quiet-import", "INVARIANT NoSilentObject", "", ""), tlcInvariantExit, "Invariant NoSilentObject is violated."},
		{"CreateReservation-clean-live", reservationModel, reservationVariant(t, "clean-live", "INVARIANT NoLiveRunRemoved", "", ""), tlcInvariantExit, violatedLiveRun},
		{"CreateReservation-clean-orphan", reservationModel, reservationVariant(t, "clean-orphan", "INVARIANT NoLiveRunRemoved", "", ""), tlcInvariantExit, violatedLiveRun},
		{"CreateReservation-pid-only", reservationModel, reservationVariant(t, "pid-only", "INVARIANT UniqueTokensNotRefused", "", ""), tlcInvariantExit, violatedUniqueTokens},
		{"CreateReservation-pid-only-settles", reservationModel, reservationVariant(t, "pid-only", "PROPERTY NextApplySettles", "", ""), tlcLivenessExit, violatedLiveness},
		// What an exclusive lease check or a held ID private to one provider would allow.
		// TestReplanningDistinctIDsAtOnceFindsNoDuplicate and
		// TestAccGeneratedCreate_RefusesATokenHeldAtAnotherAddress replay these two traces.
		{"CreateReservation-exclusive-probe", reservationModel, reservationVariant(t, "none", "INVARIANT UniqueTokensNotRefused", "SharedProbe", "FALSE"), tlcInvariantExit, violatedUniqueTokens},
		{"CreateReservation-private-held", reservationModel, reservationVariant(t, "none", "INVARIANT OneAddressPerObject", "SharedHeld", "FALSE"), tlcInvariantExit, violatedOneAddress},
		// Conditions the guarantees need.
		{"CreateReservation-long-idle", reservationModel, reservationVariant(t, "none", "INVARIANT NoLiveRunRemoved", "LongIdle", "TRUE"), tlcInvariantExit, violatedLiveRun},
		{"CreateReservation-token-reuse", reservationModel, reservationVariant(t, "none", "INVARIANT NoForeignAdoption", "TokenReuse", "TRUE"), tlcInvariantExit, violatedAdoption},
		{"CreateReservation-user-deletes", reservationModel, reservationVariant(t, "none", "INVARIANT OneAddressPerObject", "UserDeletes", "TRUE"), tlcInvariantExit, violatedOneAddress},
		{createModel, createModel, config(t, createModel), 0, modelCheckPassed},
		{destroyModel, destroyModel, config(t, destroyModel), 0, modelCheckPassed},
		{poolModel, poolModel, config(t, poolModel), 0, modelCheckPassed},
		{reservationModel, reservationModel, config(t, reservationModel), 0, modelCheckPassed},
	}
}
