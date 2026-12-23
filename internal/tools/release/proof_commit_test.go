package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/cliout"
)

type proofCommitCase struct {
	dir, commit, evidence, workflow string
}

func syntheticProofCommit(t *testing.T, edit func(*proofRecordFixture, *proofRecordFixture), extra bool) proofCommitCase {
	t.Helper()
	return syntheticProofCommitVersion(t, 2, edit, extra)
}

func syntheticProofCommitVersion(t *testing.T, version int, edit func(*proofRecordFixture, *proofRecordFixture), extra bool) proofCommitCase {
	t.Helper()
	dir := t.TempDir()
	testGit(t, dir, "init", "-q")
	workflow := filepath.Join(dir, ".github/workflows/ci.yml")
	if err := os.MkdirAll(filepath.Dir(workflow), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workflow, []byte(proofWorkflowFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".go-release-version"), []byte("1.27.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeOverrideTestRules(t, dir)
	testGit(t, dir, "add", ".")
	testGit(t, dir, "commit", "-qm", "Provider source")
	base := testGit(t, dir, "rev-parse", "HEAD")
	kind, hardware := proofFixtures()
	kind.GoVersion, hardware.GoVersion = "go1.27.5", "go1.27.5"
	kind.Commit, hardware.Commit = base, base
	if version == 2 {
		tree := testGit(t, dir, "rev-parse", "HEAD^{tree}")
		kind.Version, hardware.Version = version, version
		kind.Commit, hardware.Commit = "", ""
		kind.Tree, hardware.Tree = tree, tree
	}
	if edit != nil {
		edit(&kind, &hardware)
	}
	folder := filepath.Join(dir, "ci", "real-api", "release-proof")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, receipt := range map[string]proofRecordFixture{"kind.json": kind, "hardware.json": hardware} {
		data, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if extra {
		if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("unexpected source\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	testGit(t, dir, "add", ".")
	testGit(t, dir, "commit", "-qm", "Record release test results")
	evidence := testGit(t, dir, "rev-parse", "HEAD")
	testGit(t, dir, "update-ref", "refs/remotes/origin/main", base)
	testGit(t, dir, "update-ref", "refs/remotes/origin/provider-receipts", evidence)
	return proofCommitCase{dir: dir, commit: base, evidence: evidence, workflow: workflow}
}

func (c proofCommitCase) verify(t *testing.T, verified bool, signer string) (int, string) {
	t.Helper()
	return c.verifyWithEnv(t, verified, signer, env{})
}

func (c proofCommitCase) verifyWithEnv(t *testing.T, verified bool, signer string, fixtureEnv env) (int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	repo := "example/provider"
	query := func(args ...string) ([]byte, error) {
		want := "repos/" + repo + "/commits/" + c.evidence
		if len(args) != 2 || args[0] != "api" || args[1] != want {
			t.Fatalf("unexpected GitHub request %v", args)
		}
		reason := "unsigned"
		if verified {
			reason = "valid"
		}
		return []byte(fmt.Sprintf(`{"sha":%q,"author":{"login":%q},"committer":{"login":%q},"commit":{"verification":{"verified":%t,"reason":%q}}}`,
			c.evidence, signer, signer, verified, reason)), nil
	}
	fixtureEnv["GITHUB_REPOSITORY"] = repo
	fixtureEnv["GITHUB_ACTOR"] = "release-operator"
	code := verifyProofCommitCommand([]string{c.commit, c.evidence}, fixtureEnv, c.dir, query,
		cliout.New(&out), cliout.New(&errOut))
	return code, out.String() + errOut.String()
}

func TestReleaseProofCommitRefusesMissingKindStep(t *testing.T) {
	t.Parallel()
	ok := syntheticProofCommit(t, nil, false)
	if code, output := ok.verify(t, true, "release-operator"); code != 0 {
		t.Fatalf("complete signed proof returned %d\n%s", code, output)
	}
	missing := syntheticProofCommit(t, func(kind, _ *proofRecordFixture) {
		kind.Steps = kind.Steps[1:]
	}, false)
	if code, output := missing.verify(t, true, "release-operator"); code != 1 ||
		!strings.Contains(output, "kind receipt is missing required step terraform/1.15.5 verify") {
		t.Fatalf("missing signed proof step returned %d\n%s", code, output)
	}
}

func TestReleaseProofCommitRequiresBothKindFailedCreateCases(t *testing.T) {
	t.Parallel()
	for _, variant := range []string{"adopt-destroy", "replace-destroy"} {
		t.Run(variant, func(t *testing.T) {
			name := "TestAccPipeline_CreateFails/" + variant
			fixture := syntheticProofCommit(t, func(kind, _ *proofRecordFixture) {
				kind.Steps = slices.DeleteFunc(kind.Steps, func(step proofStepFixture) bool {
					return step.CLI == hardwareTerraform && step.Step == name
				})
			}, false)
			code, output := fixture.verify(t, true, "release-operator")
			if code != 1 || !strings.Contains(output, "kind receipt is missing required step "+hardwareTerraform+" "+name) {
				t.Fatalf("missing signed kind case %s returned %d\n%s", name, code, output)
			}
		})
	}
}

func TestReleaseProofCommitUsesTheTaggedAcceptanceMatrix(t *testing.T) {
	t.Parallel()
	fixture := syntheticProofCommit(t, nil, false)
	newerCI := strings.Replace(proofWorkflowFixture, "1.17.2", "1.17.3", 1)
	if err := os.WriteFile(fixture.workflow, []byte(newerCI), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, output := fixture.verify(t, true, "release-operator"); code != 0 {
		t.Fatalf("signed proof matching the tagged acceptance matrix returned %d\n%s", code, output)
	}
}

func TestReleaseProofCommitUsesTheTestedTree(t *testing.T) {
	t.Parallel()
	for _, testCase := range []struct {
		name    string
		version int
		changed bool
	}{
		{"tree receipt on a replacement commit", 2, false},
		{"tree receipt on changed source", 2, true},
		{"legacy commit receipt on a replacement commit", 1, false},
		{"legacy commit receipt on changed source", 1, true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			fixture := syntheticProofCommitVersion(t, testCase.version, nil, false)
			testedCommit := fixture.commit
			testedTree := testGit(t, fixture.dir, "rev-parse", testedCommit+"^{tree}")
			testGit(t, fixture.dir, "checkout", "--detach", testedCommit)
			if testCase.changed {
				if err := os.WriteFile(filepath.Join(fixture.dir, "source.txt"), []byte("changed\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				testGit(t, fixture.dir, "add", "source.txt")
			}
			testGit(t, fixture.dir, "commit", "--amend", "-qm", "Prepare provider source for landing")
			fixture.commit = testGit(t, fixture.dir, "rev-parse", "HEAD")
			taggedTree := testGit(t, fixture.dir, "rev-parse", "HEAD^{tree}")
			if fixture.commit == testedCommit || (taggedTree != testedTree) != testCase.changed {
				t.Fatalf("fixture did not produce the expected commit and tree: %s %s", fixture.commit, taggedTree)
			}
			testGit(t, fixture.dir, "cherry-pick", fixture.evidence)
			fixture.evidence = testGit(t, fixture.dir, "rev-parse", "HEAD")
			testGit(t, fixture.dir, "update-ref", "refs/remotes/origin/main", fixture.commit)
			testGit(t, fixture.dir, "update-ref", "refs/remotes/origin/provider-receipts", fixture.evidence)

			code, out := fixture.verify(t, true, "release-operator")
			if testCase.changed {
				if code != 1 || !strings.Contains(out, "kind receipt is for tree") {
					t.Fatalf("proof for a changed tree returned %d\n%s", code, out)
				}
			} else if code != 0 {
				t.Fatalf("proof for the same tree returned %d\n%s", code, out)
			}
		})
	}
}

func TestReleaseProofCommitRefusesUntrustedEvidence(t *testing.T) {
	t.Parallel()
	t.Run("unsigned", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, false)
		if code, output := fixture.verify(t, false, "release-operator"); code != 1 ||
			!strings.Contains(output, "GitHub did not verify the requested proof commit signature") {
			t.Fatalf("unsigned proof returned %d\n%s", code, output)
		}
	})
	t.Run("other signer", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, false)
		if code, output := fixture.verify(t, true, "another-operator"); code != 1 ||
			!strings.Contains(output, "author and signer must match the release dispatcher") {
			t.Fatalf("different signer returned %d\n%s", code, output)
		}
	})
	t.Run("extra changed path", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, true)
		if code, output := fixture.verify(t, true, "release-operator"); code != 1 ||
			!strings.Contains(output, "must add only the kind and hardware receipt files") {
			t.Fatalf("proof plus source change returned %d\n%s", code, output)
		}
	})
	t.Run("unpublished proof branch", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, false)
		testGit(t, fixture.dir, "update-ref", "refs/remotes/origin/provider-receipts", fixture.commit)
		if code, output := fixture.verify(t, true, "release-operator"); code != 1 ||
			!strings.Contains(output, "must be on a fetched origin branch outside main") {
			t.Fatalf("unpublished proof commit returned %d\n%s", code, output)
		}
	})
	t.Run("wrong parent", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, false)
		fixture.commit = fixture.evidence
		if code, output := fixture.verify(t, true, "release-operator"); code != 1 ||
			!strings.Contains(output, "must have the tagged commit as its single parent") {
			t.Fatalf("wrong proof parent returned %d\n%s", code, output)
		}
	})
	t.Run("invalid commit input", func(t *testing.T) {
		fixture := syntheticProofCommit(t, nil, false)
		fixture.evidence = "--help"
		if code, output := fixture.verify(t, true, "release-operator"); code != 1 ||
			!strings.Contains(output, "expected full tag and proof commit SHAs") {
			t.Fatalf("invalid proof commit returned %d\n%s", code, output)
		}
	})
}

func TestReleaseProofRequiresTheTaggedGoVersion(t *testing.T) {
	for _, v := range []string{"", "go1.26.12", "go1.27.5"} {
		fixture := syntheticProofCommit(t, func(kind, hardware *proofRecordFixture) { kind.GoVersion = v; hardware.GoVersion = v }, false)
		code, out := fixture.verify(t, true, "release-operator")
		if v == "go1.27.5" && code != 0 || v != "go1.27.5" && (code == 0 || !strings.Contains(out, "Go version")) {
			t.Errorf("Go %q: status %d, %s", v, code, out)
		}
	}
}
