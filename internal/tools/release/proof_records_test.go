package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

const (
	kindRecordFixture     = "ci/real-api/record.json"
	hardwareRecordFixture = "ci/real-api/hardware-record.json"
)

// releaseSequence walks a checkout through the documented order: both release
// runs, one commit with their records, the tag, the proof commit and the
// dispatcher's two checks.
type releaseSequence struct {
	dir, proof, tested string
	// set is what the hardware run leaves out, or nil for a full run.
	set *hardwareSet
}

func newReleaseSequence(t *testing.T) releaseSequence {
	t.Helper()
	s := releaseSequence{dir: t.TempDir(), proof: t.TempDir()}
	t.Chdir(s.dir)
	testGit(t, s.dir, "init", "-q")
	writeOverrideTestRules(t, s.dir)
	for path, body := range map[string]string{
		".github/workflows/ci.yml":     proofWorkflowFixture,
		".go-release-version":          strings.TrimPrefix(runtime.Version(), "go") + "\n",
		"ci/real-api/api-version":      "v1.3.2\n",
		"ci/real-api/paths":            "fake fake.txt\ncode main.go\n",
		"examples/walkthrough/main.tf": "# fixture\n",
		"fake.txt":                     "fake\n",
		"main.go":                      "package main\n",
	} {
		s.write(t, path, body)
	}
	s.commit(t, "Provider source")
	s.kindWalkthrough(t)
	s.commit(t, "Earlier kind record")
	s.tested = testGit(t, s.dir, "rev-parse", "HEAD")
	return s
}

func (s releaseSequence) write(t *testing.T, path, body string) {
	t.Helper()
	path = filepath.Join(s.dir, path)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (s releaseSequence) commit(t *testing.T, message string) {
	t.Helper()
	testGit(t, s.dir, "add", "-A")
	testGit(t, s.dir, "commit", "-qm", message)
}

func (s releaseSequence) kindWalkthrough(t *testing.T) {
	t.Helper()
	if err := realapi.WriteRecord(s.dir, "v1.3.2", "OpenTofu v1.13.11", []string{"no-hosts"}, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func (s releaseSequence) hardwareWalkthrough(t *testing.T, covered ...string) {
	t.Helper()
	code, err := realapi.TreeHash("code", s.dir)
	if err != nil {
		t.Fatal(err)
	}
	record, err := json.Marshal(realapi.HardwareRecord{Landscape: "lab", APIVersion: "v1.3.2", Code: code, Covered: covered, Ran: "2026-12-21T00:00:00Z"})
	if err != nil {
		t.Fatal(err)
	}
	s.write(t, hardwareRecordFixture, string(record))
}

// run writes the receipts and records that the two release runners leave.
func (s releaseSequence) run(t *testing.T) {
	t.Helper()
	kind, hardware := proofFixtures()
	steps := map[string][]proofStepFixture{"kind": kind.Steps, proofHardware: hardware.Steps}
	for _, environment := range []string{"kind", proofHardware} {
		s.runEnvironment(t, environment, steps[environment])
	}
}

func (s releaseSequence) runEnvironment(t *testing.T, environment string, steps []proofStepFixture) {
	t.Helper()
	e := env{"RELEASE_PROOF_DIR": s.proof, "RELEASE_CLI_DIR": s.proof}
	_, _, tree, err := releaseRunInputs(e, environment)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := newReleaseReceipt(e, environment, tree)
	if err != nil {
		t.Fatal(err)
	}
	if environment == proofHardware {
		receipt.Set = s.set
	}
	for _, row := range steps {
		if slices.ContainsFunc(receipt.Set.leftOut(), func(step stepNotRun) bool { return step.Step == row.Step }) {
			continue
		}
		receipt.Steps = append(receipt.Steps, releaseProofRow{releaseStep: releaseStep{row.CLI, row.Step}, Status: row.Status, PoolGrowth: row.PoolGrowth, GrowthShown: row.GrowthShown, ClearedTaint: row.ClearedTaint, ClusterTypeUpgrade: row.ClusterTypeUpgrade, FakeDrift: row.FakeDrift})
	}
	// Each runner starts from its own clean checkout of the tested commit.
	if environment == "kind" {
		s.kindWalkthrough(t)
		// The fixture's clock can repeat within a second.
		raw, readErr := os.ReadFile(kindRecordFixture)
		if readErr != nil {
			t.Fatal(readErr)
		}
		s.write(t, kindRecordFixture, string(raw)+"\n")
	} else if !slices.ContainsFunc(receipt.Set.leftOut(), func(step stepNotRun) bool { return step.Step == stepRest }) {
		s.hardwareWalkthrough(t, "k0rdent_instance_group", "k0rdent_vpc_peering")
	}
	if err := writeReleaseReceipt(s.proof, receipt); err != nil {
		t.Fatal(err)
	}
	if environment == "kind" {
		testGit(t, s.dir, "stash", "-q")
	} else {
		testGit(t, s.dir, "stash", "pop", "-q")
	}
}

// dispatch tags HEAD, commits the receipts on their own branch and runs the
// dispatcher's record check and receipt check.
func (s releaseSequence) dispatch(t *testing.T) (code int, output string, records error) {
	t.Helper()
	return s.dispatchAs(t, "v0.2.0")
}

func (s releaseSequence) dispatchAs(t *testing.T, tag string) (code int, output string, records error) {
	t.Helper()
	records = realapi.CheckRecord(s.dir, true, io.Discard)
	testGit(t, s.dir, "tag", "-a", "-m", tag, tag)
	commit := testGit(t, s.dir, "rev-parse", tag+"^{commit}")
	testGit(t, s.dir, "switch", "-qc", "release-proof-"+tag, tag)
	for _, name := range []string{"kind.json", "hardware.json"} {
		body, err := os.ReadFile(filepath.Join(s.proof, name))
		if err != nil {
			t.Fatal(err)
		}
		s.write(t, proofDirectory+name, string(body))
	}
	s.commit(t, "Release proof for "+tag)
	proof := testGit(t, s.dir, "rev-parse", "HEAD")
	testGit(t, s.dir, "update-ref", "refs/remotes/origin/main", commit)
	testGit(t, s.dir, "update-ref", "refs/remotes/origin/release-proof-"+tag, proof)
	code, output = proofCommitCase{dir: s.dir, commit: commit, evidence: proof}.verifyWithEnv(t, true, "release-operator", env{"RELEASE_TAG": tag})
	return code, output, records
}

func TestReleaseRunsCoverTheCommitOfTheirOwnRecords(t *testing.T) {
	s := newReleaseSequence(t)
	s.run(t)
	s.commit(t, "Record the release runs")
	if changed := testGit(t, s.dir, "diff", "--name-only", s.tested, "HEAD"); changed != hardwareRecordFixture+"\n"+kindRecordFixture {
		t.Fatalf("the record commit changed %q", changed)
	}
	code, output, records := s.dispatch(t)
	if records != nil {
		t.Fatalf("the tagged records were refused: %v", records)
	}
	if code != 0 {
		t.Fatalf("the receipts from the run that wrote the records returned %d\n%s", code, output)
	}
}

func TestReleaseRunsStillCoverTheirExactTree(t *testing.T) {
	s := newReleaseSequence(t)
	s.hardwareWalkthrough(t, "k0rdent_instance_group", "k0rdent_vpc_peering")
	s.commit(t, "Earlier hardware record")
	s.run(t)
	testGit(t, s.dir, "restore", ".")
	if code, output, records := s.dispatch(t); records != nil || code != 0 {
		t.Fatalf("receipts for the exact tagged tree returned %d, %v\n%s", code, records, output)
	}
}

// Each case plants one change next to the record commit or in a receipt.
func TestReleaseRunsRefuseOtherChanges(t *testing.T) {
	const outside = "They differ outside the two real-API records"
	replace := func(path, before, after string) func(*testing.T, releaseSequence) {
		return func(t *testing.T, s releaseSequence) {
			body := string(readFile(t, path))
			if !strings.Contains(body, before) {
				t.Fatalf("%s doesn't contain %q", path, before)
			}
			s.write(t, path, strings.Replace(body, before, after, 1))
		}
	}
	git := func(args ...string) func(*testing.T, releaseSequence) {
		return func(t *testing.T, s releaseSequence) { testGit(t, s.dir, args...) }
	}
	receipt := func(environment string, edit func(*releaseReceipt)) func(*testing.T, releaseSequence) {
		return func(t *testing.T, s releaseSequence) {
			path := filepath.Join(s.proof, environment+".json")
			r, err := decodeReleaseReceipt(readFile(t, path))
			if err != nil {
				t.Fatal(err)
			}
			edit(&r)
			if err := writeHardwareJSON(path, r); err != nil {
				t.Fatal(err)
			}
		}
	}
	swap := func(path string, create func(string) error) func(*testing.T, releaseSequence) {
		return func(t *testing.T, _ releaseSequence) {
			if err := os.Rename(path, path+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := create(path); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, tc := range []struct {
		name  string
		plant func(*testing.T, releaseSequence)
		want  string
		// recordsPass marks a change that the record check alone accepts.
		recordsPass bool
	}{
		{"changed source", replace("main.go", "main", "other"), outside, false},
		{"changed file outside the code digest", replace(".github/public-text/hashed.txt", "gh-login", "changed"), outside, true},
		{"changed mode", func(t *testing.T, _ releaseSequence) {
			if err := os.Chmod("main.go", 0o755); err != nil {
				t.Fatal(err)
			}
		}, outside, true},
		{"renamed file", git("mv", "examples/walkthrough/main.tf", "examples/walkthrough/other.tf"), outside, true},
		{"deleted file", git("rm", "-q", ".github/public-text/hashed.txt"), outside, true},
		{"file added beside the records", func(t *testing.T, s releaseSequence) { s.write(t, "ci/real-api/extra.json", "{}") }, outside, true},
		{"executable record", func(t *testing.T, _ releaseSequence) {
			if err := os.Chmod(kindRecordFixture, 0o755); err != nil {
				t.Fatal(err)
			}
		}, "has mode 100755 for ci/real-api/record.json", true},
		{"symlink for the kind record", swap(kindRecordFixture, func(path string) error { return os.Symlink("record.json.moved", path) }),
			"has mode 120000 for ci/real-api/record.json", true},
		{"symlink for the hardware record", swap(hardwareRecordFixture, func(path string) error { return os.Symlink("hardware-record.json.moved", path) }),
			"has mode 120000 for ci/real-api/hardware-record.json", true},
		{"directory for the hardware record", swap(hardwareRecordFixture, func(path string) error {
			if err := os.Mkdir(path, 0o755); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(path, "record"), []byte("{}"), 0o600)
		}), "has mode 40000 for ci/real-api/hardware-record.json", false},
		{"deleted kind record", func(t *testing.T, _ releaseSequence) {
			if err := os.Remove(kindRecordFixture); err != nil {
				t.Fatal(err)
			}
		}, outside, false},
		{"hardware record left out", func(t *testing.T, _ releaseSequence) {
			if err := os.Remove(hardwareRecordFixture); err != nil {
				t.Fatal(err)
			}
		}, "doesn't match the tagged ci/real-api/hardware-record.json", false},
		{"edited kind record", replace(kindRecordFixture, `"no-hosts"`, ""), "doesn't match the tagged ci/real-api/record.json", true},
		{"edited hardware record", replace(hardwareRecordFixture, `"k0rdent_vpc_peering"`, `"k0rdent_vpc_peering","k0rdent_file_store"`),
			"doesn't match the tagged ci/real-api/hardware-record.json", true},
		{"receipt without a source hash", receipt("kind", func(r *releaseReceipt) { r.Source = "" }), "needs a full source tree SHA in version 3", true},
		{"receipt with another source hash", receipt(proofHardware, func(r *releaseReceipt) { r.Source = strings.Repeat("1", 40) }), "hardware receipt is for tree", true},
		{"receipt without a record hash", receipt(proofHardware, func(r *releaseReceipt) { r.Record = "" }), "hardware receipt doesn't match", true},
		{"version 2 receipt", receipt("kind", func(r *releaseReceipt) { r.Version, r.Source, r.Record = 2, "", "" }), "kind receipt is for tree", true},
		{"version 2 receipt with version 3 fields", receipt("kind", func(r *releaseReceipt) { r.Version = 2 }), "has version 3 fields in version 2", true},
		{"unknown receipt version", receipt("kind", func(r *releaseReceipt) { r.Version = 4 }), "unsupported version 4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newReleaseSequence(t)
			s.run(t)
			tc.plant(t, s)
			s.commit(t, "Record the release runs")
			code, output, records := s.dispatch(t)
			if (records == nil) != tc.recordsPass {
				t.Errorf("the record check returned %v, want a pass: %t", records, tc.recordsPass)
			}
			if code != 1 || !strings.Contains(output, tc.want) {
				t.Fatalf("want a refusal containing %q, got exit %d\n%s", tc.want, code, output)
			}
		})
	}
}

func TestReleaseRunsRefuseADeletedHardwareRecord(t *testing.T) {
	s := newReleaseSequence(t)
	s.hardwareWalkthrough(t, "k0rdent_instance_group")
	s.commit(t, "Earlier hardware record")
	s.run(t)
	if err := os.Remove(hardwareRecordFixture); err != nil {
		t.Fatal(err)
	}
	s.commit(t, "Drop the hardware record")
	code, output, records := s.dispatch(t)
	if records == nil || code != 1 || !strings.Contains(output, "outside the two real-API records") {
		t.Fatalf("a deleted hardware record returned %d, %v\n%s", code, records, output)
	}
}

// Git builds the same tree from an index that holds empty records.
func TestSourceTreeMatchesGit(t *testing.T) {
	s := newReleaseSequence(t)
	s.hardwareWalkthrough(t, "k0rdent_instance_group")
	s.commit(t, "Hardware record")
	tree := testGit(t, s.dir, "rev-parse", "HEAD^{tree}")
	got, err := sourceTree(s.dir, tree)
	if err != nil {
		t.Fatal(err)
	}
	s.write(t, kindRecordFixture, "")
	s.write(t, hardwareRecordFixture, "")
	testGit(t, s.dir, "add", "-A")
	if want := testGit(t, s.dir, "write-tree"); got != want || got == tree {
		t.Fatalf("source tree %s, want %s", got, want)
	}
}
