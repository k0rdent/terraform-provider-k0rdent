package realapi

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
)

func TestMain(m *testing.M) {
	if os.Getenv(sweepTerraformHelper) != "" {
		os.Args = append([]string{os.Args[0], "-test.run=^TestSweepTerraformHelper$", "--"}, os.Args[1:]...)
	}
	testutil.IsolateGitEnv()
	os.Exit(m.Run())
}

func TestHashFileBatchesRejectsNonHexOutput(t *testing.T) {
	dir := t.TempDir()
	bad := strings.Repeat("g", 40)
	script := "#!/bin/sh\n[ \"$1 $2 $3 $4\" = '-c core.fsmonitor=false hash-object --' ] || exit 1\nprintf '%s\\n' " + bad + "\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	hashes, err := hashFileBatches(dir, []string{"file.txt"})
	if len(hashes) != 0 || err == nil || !strings.Contains(err.Error(), "invalid Git object ID") {
		t.Fatalf("hashFileBatches returned %q, %v for non-hex Git output", hashes, err)
	}
}

// treeFiles is a throwaway tree shaped like this repository, for what the
// record's hashes cover.
var treeFiles = map[string]string{
	managedResourceFloor:                           "k0rdent_kubernetes_cluster\nk0rdent_network\n",
	"ci/real-api/api-version":                      "v1.3.0-rc.5\n",
	"ci/fake-drift-accepted.json":                  "[]\n",
	"ci/real-api/lifecycle/main.tf":                "# lifecycle\n",
	"ci/real-api/peering/main.tf":                  "# peering\n",
	"internal/tools/fakeapi/main.go":               "package main\n",
	"internal/tools/fakedrift/main.go":             "package main\n",
	"internal/tools/realapi/main.go":               "package main\n",
	"internal/realapi/check.go":                    "package realapi\n",
	"internal/realapi/capture.go":                  "package realapi\n",
	"internal/realapi/coverage.go":                 "package realapi\n",
	"internal/realapi/cli.go":                      "package realapi\n",
	"internal/realapi/creating.go":                 "package realapi\n",
	"internal/realapi/hardware.go":                 "package realapi\n",
	"internal/execpath/execpath.go":                "package execpath\n",
	"internal/realapi/kubernetes.go":               "package realapi\n",
	"internal/realapi/cleared_taint.go":            "package realapi\n",
	"internal/realapi/hardware_catalog_proof.go":   "package realapi\n",
	"internal/realapi/hardware_expected.go":        "package realapi\n",
	"internal/realapi/fake_drift.go":               "package realapi\n",
	"internal/realapi/hardware_limits.go":          "package realapi\n",
	"internal/realapi/hardware_final.go":           "package realapi\n",
	"internal/realapi/hardware_outputs.go":         "package realapi\n",
	"internal/realapi/hardware_peering_proof.go":   "package realapi\n",
	"internal/realapi/hardware_planned.go":         "package realapi\n",
	"internal/realapi/hardware_reads.go":           "package realapi\n",
	"internal/realapi/hardware_retry.go":           "package realapi\n",
	"internal/realapi/hardware_settle.go":          "package realapi\n",
	"internal/realapi/hardware_names.go":           "package realapi\n",
	"internal/realapi/hardware_sweep_records.go":   "package realapi\n",
	"internal/realapi/hardware_version_upgrade.go": "package realapi\n",
	"internal/realapi/hardware_walkthrough.go":     "package realapi\n",
	"internal/realapi/pool_layout.go":              "package realapi\n",
	"internal/realapi/pool_check.tf":               "# pool check\n",
	"internal/realapi/pool_override.tf":            "# pool override\n",
	"internal/realapi/pool_metadata.go":            "package realapi\n",
	"internal/realapi/pool_nodes.go":               "package realapi\n",
	"internal/realapi/inventory.go":                "package realapi\n",
	"internal/realapi/record.go":                   "package realapi\n",
	"internal/realapi/record_carry.go":             "package realapi\n",
	"internal/realapi/live_results.go":             "package realapi\n",
	"internal/realapi/process_unix.go":             "package realapi\n",
	"internal/realapi/process_windows.go":          "package realapi\n",
	"internal/realapi/stack.go":                    "package realapi\n",
	"internal/realapi/storage_reclaim.go":          "package realapi\n",
	"internal/realapi/sweep_create_review.go":      "package realapi\n",
	"internal/realapi/sweep_pending_create.go":     "package realapi\n",
	"internal/realapi/sweep_lock_other.go":         "package realapi\n",
	"internal/realapi/sweep_lock_unix.go":          "package realapi\n",
	"internal/realapi/tf.go":                       "package realapi\n",
	"internal/realapi/tf_args.go":                  "package realapi\n",
	"internal/realapi/live.go":                     "package realapi\n",
	"internal/repocheck/check.go":                  "package repocheck\n",
	"internal/walkthrough/walkthrough.go":          "package walkthrough\n",
	"examples/live/main.tf":                        "# live\n",
	"examples/walkthrough/look/main.tf":            "# look\n",
	"main.go":                                      "package main\n",
	"go.mod":                                       "module example.com/p\n",
	"go.sum":                                       "",
	"internal/k0rdent/client.go":                   "package k0rdent\n",
	"internal/provider/resource.go":                "package provider\n",
	"internal/provider/resource_test.go":           "package provider\n",
	"internal/acceptance/lifecycle_test.go":        "package acceptance\n",

	"internal/realapi/hardware_child_lock_other.go":      "package realapi\n",
	"internal/realapi/hardware_child_lock_unix.go":       "package realapi\n",
	"internal/realapi/hardware_sweep_create_proof.go":    "package realapi\n",
	"internal/realapi/sweep_proxy_access.go":             "package realapi\n",
	"internal/realapi/hardware_file_store_failure.go":    "package realapi\n",
	"internal/realapi/walkthrough_file_store_failure.go": "package realapi\n",
}

var testManagedResources = []string{"k0rdent_kubernetes_cluster", "k0rdent_network"}

func newTree(t *testing.T) string {
	t.Helper()
	return newTreeAt(t, t.TempDir())
}

func newTreeAt(t *testing.T, repo string) string {
	t.Helper()
	paths, err := os.ReadFile("../../" + pathsFile)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{pathsFile: string(paths)}
	for k, v := range treeFiles {
		files[k] = v
	}
	for name, body := range files {
		write(t, filepath.Join(repo, name), body)
	}
	gitIn(t, repo, "init", "-q")
	gitIn(t, repo, "add", "-A")
	return repo
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, string(b)+s)
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = testutil.GitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
	}
}

// record writes tree's record as a run that ended with step would, against
// api, with the gaps and the hashing named.
func record(t *testing.T, tree, api, step string, hashing int, gaps ...string) {
	t.Helper()
	r := Record{Hashing: hashing, Lists: map[string]string{}, APIVersion: api, Ran: "2026-11-03T00:00:00Z",
		Steps: orderedSteps{{"fake drift", step}, {"live", "PASS"}, {"real/destroy inventory", "PASS"},
			{"real-walkthrough/look-destroy inventory", "PASS"}}, LandscapeGaps: append([]string{}, gaps...),
		Managed: testManagedResources}
	h, err := treeHashes(tree, true, Hashing)
	if err != nil {
		t.Fatal(err)
	}
	r.Fake, r.Code, r.Lists["fake"], r.Lists["code"] = h.fake, h.code, h.fakeList, h.codeList
	if err := writeJSON(tree, recordFile, r); err != nil {
		t.Fatal(err)
	}
}

func TestCheckRecordRequiresLifecycleSteps(t *testing.T) {
	for _, missing := range []string{"live", "fake drift"} {
		t.Run(missing, func(t *testing.T) {
			repo := newTree(t)
			record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
			path := filepath.Join(repo, recordFile)
			var saved Record
			if err := readJSON(filepath.Dir(path), filepath.Base(path), &saved); err != nil {
				t.Fatal(err)
			}
			saved.Steps = slices.DeleteFunc(saved.Steps, func(step [2]string) bool { return step[0] == missing })
			if err := writeJSON(filepath.Dir(path), filepath.Base(path), saved); err != nil {
				t.Fatal(err)
			}
			failsWith(t, "release without "+missing, repo, true, "missing required passing steps: "+missing)
		})
	}
}

func TestTreeHashDisablesGitFSMonitor(t *testing.T) {
	repo := newTree(t)
	const hook = ".git/fsmonitor-hook"
	const marker = ".git/fsmonitor-ran"
	script := "#!/bin/sh\n: > " + marker + "\nprintf 'fixture\\000'\n"
	if err := os.WriteFile(filepath.Join(repo, hook), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "config", "--local", "core.fsmonitor", hook)

	if _, err := TreeHash("code", repo); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, marker)); !os.IsNotExist(err) {
		t.Fatalf("expected the fsmonitor marker to be absent after TreeHash, stat returned %v", err)
	}
}

func TestQuotedPathChangesCodeHash(t *testing.T) {
	repo := newTree(t)
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	before, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(repo, "examples/live/é.tf"), "# unicode path\n")
	gitIn(t, repo, "add", "--", "examples/live/é.tf")
	after, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatalf("adding a quoted Terraform path left code hash %s unchanged", before)
	}
	failsWith(t, "old record after adding a quoted path", repo, true, "this release has code the last run did not")
}

func TestReviewTreeHashManyLongPaths(t *testing.T) {
	repo := newTree(t)
	longName := strings.Repeat("x", 180)
	for i := range 6000 {
		write(t, filepath.Join(repo, "internal", "provider", longName+strconv.Itoa(i)+".go"), "package provider\n")
	}
	gitIn(t, repo, "add", "-A")
	if _, err := TreeHash("code", repo); err != nil {
		if strings.Contains(err.Error(), "argument list too long") {
			t.Fatal("TreeHash rejected 6,000 ordinary long paths: argument list too long")
		}
		t.Fatalf("TreeHash rejected 6,000 ordinary long paths: %v", err)
	}
}

func TestTreeHashReturnsStatErrors(t *testing.T) {
	repo := newTree(t)
	path := filepath.Join(repo, "examples/live/loop.tf")
	if err := os.Symlink("loop.tf", path); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "--", "examples/live/loop.tf")
	if _, err := TreeHash("code", repo); err == nil || !strings.Contains(err.Error(), "loop.tf") {
		t.Fatalf("TreeHash ignored the stat error for loop.tf: %v", err)
	}
}

func TestCheckRecordRequiresDestroyInventory(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	write(t, filepath.Join(repo, "examples/walkthrough/cluster-own-project/main.tf"), "# cluster-own-project\n")
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	failsWith(t, "missing inventory for an own-project walkthrough", repo, false,
		"real-walkthrough/cluster-own-project-destroy-resources inventory",
		"the fake, the API client or the real-API check changed")
	steps := orderedSteps{
		{"real/destroy inventory", "PASS"},
		{"real-walkthrough/cluster-own-project-destroy-resources inventory", "PASS"},
		{"real-walkthrough/cluster-own-project-destroy inventory", "PASS"},
		{"real-walkthrough/look-destroy inventory", "PASS"},
	}
	if err := WriteRecord(repo, "v1.3.0-rc.5", "", nil, steps, testManagedResources); err != nil {
		t.Fatal(err)
	}
	passes(t, "every destroy inventory passed", repo, false)
}

func TestCheckRecordRequiresDestroyInventoryInBracketCheckout(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	write(t, filepath.Join(repo, "examples/walkthrough/network/main.tf"), "# network\n")
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	bracketed := filepath.Join(filepath.Dir(repo), "provider [release]")
	if err := os.Rename(repo, bracketed); err != nil {
		t.Fatal(err)
	}
	failsWith(t, "bracketed checkout without network destroy inventory", bracketed, false,
		"real-walkthrough/network-destroy inventory")
}

func TestCheckRecordRequiresZeroHostPeeringDestroyInventory(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	appendTo(t, filepath.Join(repo, managedResourceFloor), "k0rdent_vpc_peering\n")
	steps := orderedSteps{
		{"real/destroy inventory", "PASS"},
		{"real/peering-destroy inventory", "PASS"},
		{"real-walkthrough/look-destroy inventory", "PASS"},
	}
	observed := append(slices.Clone(testManagedResources), "k0rdent_vpc_peering")
	if err := WriteRecord(repo, "v1.3.0-rc.5", "", []string{"no-hosts"}, steps, observed); err != nil {
		t.Fatal(err)
	}
	passes(t, "zero-host peering with audited destroy", repo, false)

	path := filepath.Join(repo, recordFile)
	var saved Record
	if err := readJSON(filepath.Dir(path), filepath.Base(path), &saved); err != nil {
		t.Fatal(err)
	}
	saved.Steps = slices.DeleteFunc(saved.Steps, func(step [2]string) bool {
		return step[0] == "real/peering-destroy inventory"
	})
	if err := writeJSON(filepath.Dir(path), filepath.Base(path), saved); err != nil {
		t.Fatal(err)
	}
	failsWith(t, "zero-host peering without audited destroy", repo, false,
		"the record is missing destroy inventories: real/peering-destroy inventory")
}

func TestCheckRecordRequiresManagedResourceCoverage(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	passes(t, "both resources were exercised", repo, false)
	path := filepath.Join(repo, recordFile)
	var saved Record
	if err := readJSON(filepath.Dir(path), filepath.Base(path), &saved); err != nil {
		t.Fatal(err)
	}
	saved.Managed = []string{"k0rdent_kubernetes_cluster", "k0rdent_project"}
	if err := writeJSON(filepath.Dir(path), filepath.Base(path), saved); err != nil {
		t.Fatal(err)
	}
	failsWith(t, "one resource was dropped even though the total is the same", repo, false,
		"the kind run did not cover managed resources: k0rdent_network")
}

// verify runs the pull request's or the release's check of tree, and returns
// what it printed and its error.
func verify(tree string, release bool) (string, error) {
	var out bytes.Buffer
	err := CheckRecord(tree, release, &out)
	if err != nil {
		out.WriteString(err.Error())
	}
	return out.String(), err
}

func passes(t *testing.T, what, tree string, release bool, says ...string) {
	t.Helper()
	out, err := verify(tree, release)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	for _, s := range says {
		if !strings.Contains(out, s) {
			t.Errorf("%s: no %q in\n%s", what, s, out)
		}
	}
}

func failsWith(t *testing.T, what, tree string, release bool, want string, not ...string) {
	t.Helper()
	out, err := verify(tree, release)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("%s: want a failure saying %q, got %v:\n%s", what, want, err, out)
	}
	for _, n := range not {
		if strings.Contains(out, n) {
			t.Errorf("%s: blamed on %q:\n%s", what, n, out)
		}
	}
}

func hwRecord(t *testing.T, tree string, r HardwareRecord) {
	t.Helper()
	if err := writeJSON(tree, hwRecordFile, r); err != nil {
		t.Fatal(err)
	}
}

// The record check passes a record that names the tree's fake hash and API
// version, and a change to the provider or to tests alone, and fails on a
// change to the fake, a new API version, a step that didn't pass and a
// missing record. A release is held to the code hash too.
func TestCheckRecord(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	passes(t, "a matching record", repo, false)
	passes(t, "a matching record, for a release", repo, true)

	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing, "subnet-cidr", "no-file-store")
	passes(t, "a record with landscape gaps", repo, false, "without: subnet-cidr, no-file-store")
	failsWith(t, "a release with kind gaps and no hardware record", repo, true,
		"kind only, no hardware for: k0rdent_file_store, k0rdent_subnet")
	var out, stderr bytes.Buffer
	if status := Main([]string{"verify-kind-release", repo}, &out, &stderr); status != 0 ||
		!strings.Contains(out.String(), "kind only, no hardware for: k0rdent_file_store, k0rdent_subnet\n") {
		t.Fatalf("kind release check exited %d\n%s\n%s", status, &out, &stderr)
	}

	code, err := TreeHash("code", repo)
	if err != nil {
		t.Fatal(err)
	}
	hw := HardwareRecord{Landscape: "lab-a", APIVersion: "v1.3.0-rc.5", APIVersionSource: "stated by the runner", Code: code,
		Covered: []string{"k0rdent_kubernetes_cluster", "k0rdent_file_store"}, Ran: "2026-11-03T00:00:00Z"}
	hwRecord(t, repo, hw)
	failsWith(t, "a release with partial hardware coverage", repo, true, "kind only, no hardware for: k0rdent_subnet")
	hw.Covered = append(hw.Covered, "k0rdent_subnet")
	hwRecord(t, repo, hw)
	passes(t, "a release with complete hardware coverage", repo, true,
		"hardware record: API v1.3.0-rc.5 (stated by the runner) on lab-a, run 2026-11-03T00:00:00Z, covers this release")
	hw.Code, hw.Covered = "other-code", []string{"k0rdent_kubernetes_cluster", "k0rdent_file_store", "k0rdent_subnet"}
	hwRecord(t, repo, hw)
	failsWith(t, "a release with a hardware record for other code", repo, true,
		"kind only, no hardware for: k0rdent_file_store, k0rdent_subnet")
	hw.Code, hw.Covered, hw.Ran = code, []string{"k0rdent_file_store", "k0rdent_subnet"}, "2026-11-04T00:00:00Z"
	hw.Runs = []HardwareRun{{ID: "rapi-hw-1", Ran: "2026-11-03T00:00:00Z", Covered: []string{"k0rdent_file_store"}},
		{ID: "rapi-hw-2", Ran: "2026-11-04T00:00:00Z", Covered: []string{"k0rdent_subnet"}}}
	hwRecord(t, repo, hw)
	passes(t, "a release with a merged hardware record", repo, true,
		"runs rapi-hw-1, rapi-hw-2, covers this release: k0rdent_file_store, k0rdent_subnet")
	// A record with runs but no covered list still names what they cover together.
	hw.Covered = nil
	hwRecord(t, repo, hw)
	passes(t, "a release whose merged record has no covered list", repo, true, "covers this release: k0rdent_file_store, k0rdent_subnet")
	if err := os.Remove(filepath.Join(repo, hwRecordFile)); err != nil {
		t.Fatal(err)
	}

	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	appendTo(t, filepath.Join(repo, "internal/provider/resource_test.go"), "// more\n")
	appendTo(t, filepath.Join(repo, "internal/acceptance/lifecycle_test.go"), "// more\n")
	passes(t, "a change to tests alone", repo, false)
	passes(t, "a change to tests alone, for a release", repo, true)

	appendTo(t, filepath.Join(repo, "internal/provider/resource.go"), "// more\n")
	passes(t, "a comment added to the provider, for a release", repo, true)
	appendTo(t, filepath.Join(repo, "internal/provider/resource.go"), "var _ = 1\n")
	passes(t, "a change to the provider alone", repo, false)
	failsWith(t, "a change to the provider, for a release", repo, true, "this release has code the last run did not")
	out.Reset()
	stderr.Reset()
	if status := Main([]string{"verify-kind-release", repo}, &out, &stderr); status == 0 ||
		!strings.Contains(stderr.String(), "this release has code the last run did not") {
		t.Fatalf("kind release check for changed code exited %d\n%s\n%s", status, &out, &stderr)
	}
	appendTo(t, filepath.Join(repo, "internal/walkthrough/walkthrough.go"), "// more\n")
	passes(t, "a change to the walkthrough fill alone", repo, false)
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)

	for _, f := range []string{"internal/tools/fakeapi/main.go", "internal/k0rdent/client.go", "ci/fake-drift-accepted.json", "internal/realapi/check.go", "internal/tools/realapi/main.go"} {
		saved, err := os.ReadFile(filepath.Join(repo, f))
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, ".go") {
			// A comment is no change to what the code does.
			appendTo(t, filepath.Join(repo, f), "\n// more\n")
			passes(t, "a comment added to "+f, repo, false)
			appendTo(t, filepath.Join(repo, f), "\nvar _ = 1\n")
		} else {
			appendTo(t, filepath.Join(repo, f), " \n")
		}
		failsWith(t, "a change to "+f, repo, false, "the fake, the API client or the real-API check changed")
		write(t, filepath.Join(repo, f), string(saved))
	}
	passes(t, "the record again, once the fake is back", repo, false)

	write(t, filepath.Join(repo, apiVersionFile), "v1.3.0-rc.6\n")
	failsWith(t, "a new API version", repo, false, "the last run was against API v1.3.0-rc.5")
	write(t, filepath.Join(repo, apiVersionFile), "v1.3.0-rc.5\n")
	record(t, repo, "v1.3.0-rc.5", "FAIL", Hashing)
	failsWith(t, "a failed step", repo, false, "steps that did not pass: fake drift")
	if err := os.Remove(filepath.Join(repo, recordFile)); err != nil {
		t.Fatal(err)
	}
	failsWith(t, "no record", repo, false, "no ci/real-api/record.json")
}

func TestVerifyFindsRepositoryFromSubdirectory(t *testing.T) {
	repo := newTree(t)
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	spaced := newTreeAt(t, filepath.Join(t.TempDir(), "repository "))
	record(t, spaced, "v1.3.0-rc.5", "PASS", Hashing)
	release := newTree(t)
	write(t, filepath.Join(release, apiVersionFile), "v1.3.0-rc.6\n")
	record(t, release, "v1.3.0-rc.6", "PASS", Hashing)
	for _, tc := range []struct {
		name, dir, version, scope string
		args                      []string
	}{
		{"verify at root", repo, "v1.3.0-rc.5", "fake", []string{"verify"}},
		{"verify in subdirectory", filepath.Join(repo, "internal"), "v1.3.0-rc.5", "fake", []string{"verify"}},
		{"verify at root with trailing space", spaced, "v1.3.0-rc.5", "fake", []string{"verify"}},
		{"verify below root with trailing space", filepath.Join(spaced, "internal"), "v1.3.0-rc.5", "fake", []string{"verify"}},
		{"implicit release in subdirectory", filepath.Join(repo, "internal"), "v1.3.0-rc.5", "release", []string{"verify-release"}},
		{"implicit release below root with trailing space", filepath.Join(spaced, "internal"), "v1.3.0-rc.5", "release", []string{"verify-release"}},
		{"explicit release tree", filepath.Join(repo, "internal"), "v1.3.0-rc.6", "release", []string{"verify-release", release}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runMain(t, tc.dir, tc.args...)
			if code != 0 || !strings.Contains(out, "real-api record: API "+tc.version) || !strings.Contains(out, "covers this "+tc.scope) {
				t.Fatalf("verification exited %d:\n%s", code, out)
			}
		})
	}
}

// A release tree is hashed by its own ci/real-api/paths, and a change to the
// lists or to the hashing says so plainly rather than blaming the code. An
// entry has to be one path that matches a file.
func TestCheckRecordReadsTheTreesOwnLists(t *testing.T) {
	t.Parallel()
	tagged := newTree(t)
	appendTo(t, filepath.Join(tagged, pathsFile), "code scripts/extra.sh\n")
	write(t, filepath.Join(tagged, "scripts/extra.sh"), "echo extra\n")
	record(t, tagged, "v1.3.0-rc.5", "PASS", Hashing)
	passes(t, "a release tree with lists of its own", tagged, true)
	appendTo(t, filepath.Join(tagged, "scripts/extra.sh"), "echo more\n")
	failsWith(t, "a change to a file only the release tree's list covers", tagged, true, "this release has code the last run did not")
	record(t, tagged, "v1.3.0-rc.5", "PASS", Hashing)
	appendTo(t, filepath.Join(tagged, pathsFile), "code examples\n")
	failsWith(t, "a release tree whose code list changed", tagged, true, "the paths the code hash covers, in ci/real-api/paths, changed", "has code the last run did not")
	appendTo(t, filepath.Join(tagged, pathsFile), "fake examples\n")
	failsWith(t, "a release tree whose fake list changed", tagged, true, "the paths the fake hash covers, in ci/real-api/paths, changed")
	record(t, tagged, "v1.3.0-rc.5", "PASS", 0)
	failsWith(t, "a record hashed another way", tagged, true, "version 0 of the hashing", "has code the last run did not")
	if err := os.Remove(filepath.Join(tagged, pathsFile)); err != nil {
		t.Fatal(err)
	}
	failsWith(t, "a release tree with no ci/real-api/paths", tagged, true, "has no ci/real-api/paths")

	repo := newTree(t)
	saved, err := os.ReadFile(filepath.Join(repo, pathsFile))
	if err != nil {
		t.Fatal(err)
	}
	record(t, repo, "v1.3.0-rc.5", "PASS", Hashing)
	for entry, want := range map[string]string{
		"code examples/live # make live":   "has a # or a space in its path",
		"code examples/live examples/walk": "has a # or a space in its path",
		"code examples/livee":              "matches no file",
		"skip internal/acceptanc":          "matches no file",
		"fake":                             "the fake line names no path",
		"fakes internal":                   "a line starts with fakes, want fake, code or skip",
	} {
		write(t, filepath.Join(repo, pathsFile), string(saved)+entry+"\n")
		failsWith(t, "the paths entry "+entry, repo, true, want)
		failsWith(t, "the paths entry "+entry+", for a pull request", repo, false, want)
	}
	write(t, filepath.Join(repo, pathsFile), string(saved))
	passes(t, "the paths file again, once each entry matches", repo, true)
}

// A fixed tree's hashes stay what they were for this Hashing, so a change to
// how a hash is made can't land without a bump. They're the hashes the shell
// check made for the same tree.
func TestTheHashingIsPinned(t *testing.T) {
	t.Parallel()
	tree := t.TempDir()
	write(t, filepath.Join(tree, pathsFile), "fake a.txt\nfake ci/real-api/paths\ncode b\nskip b/x_test.go\n")
	write(t, filepath.Join(tree, "a.txt"), "a\n")
	write(t, filepath.Join(tree, "b/c.go"), "c\n")
	write(t, filepath.Join(tree, "b/x_test.go"), "t\n")
	gitIn(t, tree, "init", "-q")
	var got []string
	for _, h := range []string{"fake", "code"} {
		hash, err := TreeHash(h, tree)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, hash)
	}
	for _, h := range []string{"fake", "code"} {
		list, err := ListHash(h, tree)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, list)
	}
	pinned := map[int]string{
		1: "c7f8c54ceb695a3b9641b9aece3ab668d48da527 3e0ea2d0ead96d125178acf6538783c0141da67d 7a788afd4940282591e6e7f0234ab7151234835b f99afcc51ffee5e2dc206960c5e8867943ae6261",
		2: "c7f8c54ceb695a3b9641b9aece3ab668d48da527 f00f8fe0ec76fa52e2886a490245a67d4aa3dfc7 7a788afd4940282591e6e7f0234ab7151234835b f99afcc51ffee5e2dc206960c5e8867943ae6261",
	}
	// A release branch's record names version 1, and main's code checks it,
	// so version 1 has to keep making the hashes it made.
	l, err := readPathLists(tree)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := l.treeHash("code", tree, 1); err != nil || code != strings.Fields(pinned[1])[1] {
		t.Fatalf("version 1's code hash of a fixed tree changed: got %s (%v), want %s", code, err, strings.Fields(pinned[1])[1])
	}
	want, ok := pinned[Hashing]
	if !ok {
		t.Fatalf("Hashing is %d, and this test has no hashes pinned for it. Add: %d: %q", Hashing, Hashing, strings.Join(got, " "))
	}
	if strings.Join(got, " ") != want {
		t.Fatalf("the hashes of a fixed tree changed, and Hashing is still %d: got %s, want %s. Every committed record on every branch would stop matching, blamed on the code. Bump Hashing, and pin the new hashes here under it", Hashing, strings.Join(got, " "), want)
	}
}

// A record round-trips with its steps in order, so a failure names them in
// the order the run wrote them.
func TestHardwareMergeSeparatesAPIAndLandscape(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		oldAPI, oldLandscape   string
		newLandscape           string
		wantCoverage, wantRuns []string
	}{
		{"different API", "v1.3.0", "lab-b", "", []string{"group"}, []string{"new"}},
		{"different landscape", "v1.3.1", "lab-a", "", []string{"group"}, []string{"new"}},
		{"generic old landscape", "v1.3.1", "hardware", "hardware", []string{"group"}, []string{"new"}},
		{"generic new landscape", "v1.3.1", "lab-b", "hardware", []string{"group"}, []string{"new"}},
		{"matching record", "v1.3.1", "lab-b", "", []string{"cluster", "group"}, []string{"old", "new"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hardware.json")
			old := HardwareRecord{Code: "same-code", APIVersion: tc.oldAPI, Landscape: tc.oldLandscape,
				Covered: []string{"cluster"}, Runs: []HardwareRun{{ID: "old", Covered: []string{"cluster"}}}}
			if err := writeJSON(filepath.Dir(path), filepath.Base(path), old); err != nil {
				t.Fatal(err)
			}
			current := HardwareRecord{Code: "same-code", APIVersion: "v1.3.1", Landscape: cmpOr(tc.newLandscape, "lab-b")}
			run := HardwareRun{ID: "new", Covered: []string{"group"}}
			if err := mergeHardwareRecord(filepath.Dir(path), filepath.Base(path), current, run); err != nil {
				t.Fatal(err)
			}
			var got HardwareRecord
			if err := readJSON(filepath.Dir(path), filepath.Base(path), &got); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Covered, tc.wantCoverage) {
				t.Errorf("coverage = %v, want %v", got.Covered, tc.wantCoverage)
			}
			var runs []string
			for _, r := range got.Runs {
				runs = append(runs, r.ID)
			}
			if !slices.Equal(runs, tc.wantRuns) {
				t.Errorf("runs = %v, want %v", runs, tc.wantRuns)
			}
		})
	}
}

func TestRecordKeepsItsStepOrder(t *testing.T) {
	t.Parallel()
	want := Record{Steps: orderedSteps{{"live", "FAIL"}, {"fake drift", "FAIL"}, {"apply", "PASS"}}}
	raw, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Record
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.Steps, want.Steps) {
		t.Errorf("steps after the write-read round trip = %q, want %q", got.Steps, want.Steps)
	}
}

// codeOnly lists standalone live commands and release fixtures. The code
// hash covers those files. The real API comparison also uses the fake hash.
var codeOnly = []string{"hardware_storage_class.go", "live.go", "scope_permissions.go", "scope_project.go", "storage.go"}

// Every file of the check is in the fake hash, so a new one can't land in
// the code hash alone by default.
func TestEveryFileOfTheCheckIsHashed(t *testing.T) {
	t.Parallel()
	l, err := readPathLists("../..")
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		listed := slices.Contains(l.fake, "internal/realapi/"+f)
		switch {
		case strings.HasSuffix(f, "_test.go"):
		case slices.Contains(codeOnly, f) && listed:
			t.Errorf("%s belongs to a standalone live command or a release fixture, and %s puts it in the fake hash", f, pathsFile)
		case !slices.Contains(codeOnly, f) && !listed:
			t.Errorf("%s is part of the check, and %s doesn't put it in the fake hash. Add \"fake internal/realapi/%s\"", f, pathsFile, f)
		}
	}
}

// A comment change leaves a Go file's version 2 hash alone, and a code or
// directive change moves it.
func TestGoTokensIgnoreCommentsNotCodeOrDirectives(t *testing.T) {
	t.Parallel()
	const base = "package p\n\n// F does a thing.\nfunc F() int { return 1 }\n"
	hash := func(src string) string { return gitBlobHash(goTokens("p.go", []byte(src))) }
	cmd := exec.Command("git", "hash-object", "--stdin")
	cmd.Dir = t.TempDir()
	cmd.Stdin = bytes.NewReader(goTokens("p.go", []byte(base)))
	want, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(want)) != hash(base) {
		t.Fatalf("token blob hash = %q, Git returned %q, %v", hash(base), want, err)
	}
	for _, c := range []struct {
		name, src string
		same      bool
	}{
		{"a comment changed", "package p\n\n// F does another thing.\nfunc F() int { return 1 }\n", true},
		{"a comment removed", "package p\n\nfunc F() int { return 1 }\n", true},
		{"comments added around and inside", "package p\n\n// F does a thing.\n// It returns one.\nfunc F() int { return 1 /* still one */ } // done\n", true},
		{"a value changed", "package p\n\n// F does a thing.\nfunc F() int { return 2 }\n", false},
		{"a build constraint added", "//go:build linux\n\npackage p\n\n// F does a thing.\nfunc F() int { return 1 }\n", false},
		{"a string changed", "package p\n\n// F does a thing.\nfunc F() string { return `a\n\nb` }\n", false},
	} {
		if got := hash(c.src) == hash(base); got != c.same {
			t.Errorf("%s: same hash %t, want %t", c.name, got, c.same)
		}
	}
	if got := string(goTokens("bad.go", []byte("package p\nvar s = \"open"))); got != "package p\nvar s = \"open" {
		t.Errorf("a file that doesn't scan should be taken as it is, got %q", got)
	}
}
