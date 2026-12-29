package realapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// A hardware run evaluates the provider and the fake separately. This file
// compares the two recordings and supports rerunning the comparison without a
// landscape.

const inputsFile = "inputs.json"

var savedRunID = regexp.MustCompile(`^rapi-hw-[0-9]+$`)

// ValidHardwareRunID reports whether an ID names a saved hardware run.
func ValidHardwareRunID(id string) bool { return savedRunID.MatchString(id) }

// hwInputs is what the fake half of a run depends on. Preflight read some of it
// from the landscape.
type hwInputs struct {
	ID               string                `json:"id"`
	Switches         []string              `json:"switches"`
	NoShareTypes     bool                  `json:"no_share_types,omitempty"`
	Claim            bool                  `json:"claim,omitempty"`
	NoWorkerPool     bool                  `json:"no_worker_pool,omitempty"`
	BaselineFallback bool                  `json:"baseline_fallback,omitempty"`
	GroupGrows       bool                  `json:"group_grows,omitempty"`
	HostPool         string                `json:"host_pool,omitempty"`
	Layout           PoolWalkthroughLayout `json:"layout"`
	ClusterVersion   string                `json:"cluster_version,omitempty"`
	// Client is the hash of the provider and walkthrough that sent the recorded
	// requests.
	Client string `json:"client"`
}

// clientHash covers the provider and the walkthrough that drives it. The fake,
// the comparison, and the tests can change without changing what was sent.
func clientHash(repo string) (string, error) {
	return pathLists{
		fake: []string{"main.go", "go.mod", "go.sum", ".go-release-version", "examples/walkthrough", "internal"},
		skip: []string{"internal/k0rdent/fake", "internal/tools/fakeapi", "internal/tools/fakedrift", "internal/acceptance", "internal/repocheck", "*_test.go"},
	}.treeHash("fake", repo, Hashing)
}

func (hw *hwRun) saveInputs(repo string) error {
	client, err := clientHash(repo)
	if err != nil {
		return err
	}
	return writeJSON(hw.dir, inputsFile, hwInputs{ID: hw.id, Switches: hw.onSwitches, NoShareTypes: hw.noShareTypes, Claim: hw.claim,
		NoWorkerPool: hw.noWorkerPool, BaselineFallback: hw.baselineFallback, GroupGrows: hw.groupGrows, HostPool: hw.hostPool,
		Layout: hw.layout, ClusterVersion: hw.clusterVersion, Client: client})
}

// judgeRecordings compares the fake's recording in work with the landscape's.
func judgeRecordings(ctx context.Context, o *output, drift builtTool, repo, work, recording string) (verdict, detail string) {
	o.step("Fake drift: compare")
	compared, ok := compareWith(ctx, drift, repo, work, recording, "hardware", true)
	if ok {
		o.good("%s", firstLine(compared, comparedMarker))
		return "PASS", firstLine(compared, comparedMarker)
	}
	o.say("%s", compared)
	o.warn("fix the fake to answer as the real API does, or add a line with the reason to ci/fake-drift-accepted.json")
	return "FAIL", filepath.Join(work, "compare.txt")
}

func judgeAgain(id string) string {
	return "The recordings are kept. After fixing the fake or its accepted list, run make real-api-fake-drift RUN_ID=" + id
}

// failedStep is whether a step of the run failed. The comparison has its own
// verdict, so its line doesn't count.
func failedStep(results string) bool {
	for line := range strings.Lines(results) {
		if rest, failed := strings.CutPrefix(line, "FAIL"); failed && !isComparison(rest) {
			return true
		}
	}
	return false
}

func isComparison(result string) bool {
	return strings.HasPrefix(strings.TrimSpace(result), stepFakeDrift)
}

// judgeSavedRuns rechecks saved recordings against this tree's fake and
// accepted list. If no run is specified, it checks every recorded run without a
// passing comparison.
func judgeSavedRuns(ctx context.Context, o *output, repo string, ids []string) error {
	if len(ids) == 0 {
		var record HardwareRecord
		if err := readJSON(repo, hwRecordFile, &record); err != nil {
			return fmt.Errorf("restore the hardware record in %s: %w", hwRecordFile, err)
		}
		for _, run := range latestHardwareRuns(record.Runs) {
			if run.ID != "" && run.FakeDrift != "PASS" {
				ids = append(ids, run.ID)
			}
		}
		if len(ids) == 0 {
			o.note("no saved hardware comparisons to retry in %s", hwRecordFile)
			return nil
		}
	}
	var failed error
	for _, id := range ids {
		failed = errors.Join(failed, judgeSavedRun(ctx, o, repo, id))
	}
	return failed
}

func judgeSavedRun(ctx context.Context, o *output, repo, id string) error {
	if !ValidHardwareRunID(id) {
		return fail("set RUN_ID to a saved hardware run ID such as rapi-hw-123456. Got %q", id)
	}
	if _, _, err := hardwareComparison(repo, id); err != nil {
		return err
	}
	dir := filepath.Join(repo, realAPIDir, "hardware", id)
	hw, err := savedRun(o, repo, dir)
	if err != nil {
		return err
	}
	verdict, detail, err := hw.repeatFakeHalf(ctx, repo, filepath.Join(dir, "real.ndjson"))
	if err != nil {
		return fmt.Errorf("%s keeps its earlier comparison: %w", id, err)
	}
	if err := errors.Join(replaceComparison(dir, verdict, detail), recordComparison(repo, id, verdict)); err != nil {
		return err
	}
	if verdict != "PASS" {
		return fail("the fake still differs from what %s recorded. See %s", id, detail)
	}
	o.good("the comparison of %s passed. Nothing else in its record changed", id)
	return nil
}

func savedRun(o *output, repo, dir string) (*hwRun, error) {
	var in hwInputs
	if err := readJSON(dir, inputsFile, &in); err != nil {
		return nil, fmt.Errorf("restore the saved inputs for %s: %w", filepath.Base(dir), err)
	}
	if in.ID != filepath.Base(dir) {
		return nil, fail("restore the recordings for %s. Its saved inputs belong to %q", filepath.Base(dir), in.ID)
	}
	client, err := clientHash(repo)
	if err != nil {
		return nil, err
	}
	if in.Client == "" || in.Client != client {
		return nil, fail("the provider or its walkthrough changed since %s, so its recording says nothing about this tree. Run make real-api-check-hardware again", in.ID)
	}
	if info, statErr := os.Stat(filepath.Join(dir, "real.ndjson")); statErr != nil || info.Size() == 0 {
		return nil, fail("%s has no recording of the landscape. Restore its real.ndjson recording", in.ID)
	}
	work, err := os.MkdirTemp(dir, "compare-")
	if err != nil {
		return nil, err
	}
	return &hwRun{o: o, id: in.ID, dir: work, onSwitches: in.Switches, noShareTypes: in.NoShareTypes, claim: in.Claim,
		noWorkerPool: in.NoWorkerPool, baselineFallback: in.BaselineFallback, groupGrows: in.GroupGrows, hostPool: in.HostPool,
		layout: in.Layout, clusterVersion: in.ClusterVersion}, nil
}

// repeatFakeHalf runs the walkthroughs against this tree's fake and compares
// them with the recording. An error means there's no new verdict.
func (hw *hwRun) repeatFakeHalf(ctx context.Context, repo, recording string) (verdict, detail string, err error) {
	bin, err := terraformBin()
	if err != nil {
		return "", "", err
	}
	hw.o.step("Build")
	t, err := buildTools(ctx, hw.o, repo, hw.dir)
	if err != nil {
		return "", "", err
	}
	hw.r = &tfRun{o: hw.o, bin: bin, ownGroup: true, hardware: true, lost: map[string]bool{}}
	var servers []*server
	defer func() {
		for _, s := range servers {
			s.stop()
		}
	}()
	if err := hw.fakeHalf(ctx, repo, t, hw.runners(t), &servers); err != nil {
		return "", "", err
	}
	if !passed(hw.o, filepath.Join(hw.dir, "fake"), "fake walkthroughs") {
		return "", "", errors.New("the walkthroughs against the fake didn't pass")
	}
	verdict, detail = judgeRecordings(ctx, hw.o, t.drift, repo, hw.dir, recording)
	return verdict, detail, stoppedBy(ctx)
}

// replaceComparison rewrites the comparison's line in results.txt and leaves
// every other line as it is.
func replaceComparison(dir, verdict, detail string) error {
	raw, err := readTreeFile(dir, "results.txt")
	if err != nil {
		return err
	}
	lines := slices.DeleteFunc(slices.Collect(strings.Lines(string(raw))), func(line string) bool {
		return resultLine.MatchString(line) && isComparison(line[len("PASS "):])
	})
	lines = append(lines, resultText(verdict, stepFakeDrift, detail)+"\n")
	return os.WriteFile(filepath.Join(dir, "results.txt"), []byte(strings.Join(lines, "")), 0o600)
}

func hardwareComparison(repo, id string) (HardwareRecord, int, error) {
	var record HardwareRecord
	if err := readJSON(repo, hwRecordFile, &record); err != nil {
		return record, -1, fmt.Errorf("restore %s for %s: %w", hwRecordFile, id, err)
	}
	for i, run := range slices.Backward(record.Runs) {
		if run.ID == id {
			if run.FakeDrift == "" {
				return record, -1, fail("%s has no comparison verdict in %s. Restore its record or run make real-api-check-hardware again", id, hwRecordFile)
			}
			return record, i, nil
		}
	}
	return record, -1, fail("%s is missing from %s. Restore its record or check RUN_ID", id, hwRecordFile)
}

// RequireHardwareComparisonPass checks the recorded verdict for the selected run.
func RequireHardwareComparisonPass(repo, id string) error {
	record, i, err := hardwareComparison(repo, id)
	if err != nil {
		return err
	}
	if record.Runs[i].FakeDrift != "PASS" {
		return fail("%s has no passing comparison in %s. Run make real-api-fake-drift RUN_ID=%s", id, hwRecordFile, id)
	}
	return nil
}

// recordComparison also records the version of the fake used for the verdict.
func recordComparison(repo, id, verdict string) error {
	record, i, err := hardwareComparison(repo, id)
	if err != nil {
		return err
	}
	if record.Fake, err = TreeHash("fake", repo); err != nil {
		return err
	}
	record.Runs[i].FakeDrift = verdict
	record.sumComparisons()
	return writeJSON(repo, hwRecordFile, record)
}
