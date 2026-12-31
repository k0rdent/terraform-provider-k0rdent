//go:build unix

package realapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const unknownField = "unknownToTheFake"

var clusterRead = regexp.MustCompile(`/compute/clusters/[^/]+$`)

// addUnknownField adds a field to the stand-in's cluster response that the fake
// omits.
func addUnknownField(resp *http.Response) error {
	if resp.Request.Method != http.MethodGet || resp.StatusCode != http.StatusOK || !clusterRead.MatchString(resp.Request.URL.Path) {
		return nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var cluster map[string]any
	if err = json.Unmarshal(raw, &cluster); err != nil {
		return err
	}
	cluster[unknownField] = true
	if raw, err = json.Marshal(cluster); err != nil {
		return err
	}
	resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
	resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
	return nil
}

func checkDriftDoesNotFailTheRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.surprise = true
	sc.start(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("a difference between the recordings failed the run with exit %d:\n%s", code, sc.output())
	}
	id := filepath.Base(sc.runDir())
	results := filepath.Join(sc.runDir(), "results.txt")
	sc.passed("real/full-everything-destroy", "record")
	sc.has(results, `FAIL +fake drift`)
	sc.says("isn't release evidence yet", "make real-api-fake-drift RUN_ID="+id)
	checkComparison(t, sc, "FAIL")

	if out, err := sc.judgeAgain(id); err == nil {
		t.Errorf("the same difference passed the second time:\n%s", out)
	}
	checkComparison(t, sc, "FAIL")

	list := filepath.Join(sc.repo, "ci", "fake-drift-accepted.json")
	before := readText(list)
	line := `,
{"operation": "GET /v1/regions/{region}/projects/{project}/compute/clusters/{id} 200", "field": "response $.` + unknownField + `", "side": "real", "landscape": "hardware", "reason": "Planted."}
]
`
	write(t, list, strings.TrimSuffix(strings.TrimSpace(before), "]")+line)
	if out, err := sc.judgeAgain(); err != nil {
		t.Fatalf("the accepted difference still fails: %v\n%s", err, out)
	}
	checkComparison(t, sc, "PASS")
	sc.passed("real/full-everything-destroy", "record", "fake drift")
	if text := readText(results); strings.Count(text, " fake drift ") != 1 {
		t.Errorf("want one line for the comparison:\n%s", text)
	}

	provider := filepath.Join(sc.repo, "internal", "provider", "names.go")
	write(t, provider, readText(provider)+"\nconst changedAfterTheRun = 1\n")
	if out, err := sc.judgeAgain(id); err == nil || !strings.Contains(out, "changed since "+id) {
		t.Errorf("a recording was judged for another provider: %v\n%s", err, out)
	}
	checkComparison(t, sc, "PASS")
}

func (sc *scenario) judgeAgain(ids ...string) (string, error) {
	cmd := exec.Command(filepath.Join(sc.work, "realapi"), append([]string{"fake-drift"}, ids...)...)
	cmd.Dir = sc.repo
	// Each replay starts its own fake. Use the same polling cadence as the
	// original stand-in run.
	cmd.Env = env(map[string]string{
		"REAL_API_HARDWARE_TEST_LOOPBACK": "1",
		envVar("POLL_INTERVAL"):           sc.poll,
	}, envVar("ENDPOINT"), envVar("CLIENT_ID"), envVar("CLIENT_SECRET"), envVar("API_KEY"))
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func checkComparison(t *testing.T, sc *scenario, want string) {
	t.Helper()
	var r HardwareRecord
	if err := readJSON(filepath.Dir(sc.record), filepath.Base(sc.record), &r); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.Steps, orderedSteps{{stepWalkthroughs, "PASS"}, {stepFakeDrift, want}}) || r.passedSteps() != (want == "PASS") {
		t.Errorf("steps %v, want the comparison to be %s", r.Steps, want)
	}
	if len(r.Runs) != 1 || r.Runs[0].FakeDrift != want || len(r.Runs[0].Covered) == 0 {
		t.Errorf("runs %+v, want one with comparison %s", r.Runs, want)
	}
}

func TestTheComparisonDoesNotCountAsAFailedStep(t *testing.T) {
	t.Parallel()
	for results, want := range map[string]bool{
		"PASS  build\nFAIL  fake drift    x\n":                   false,
		"FAIL  fake drift\nFAIL  real/look  exit 1\n":            true,
		"PASS  fake drift\nFAIL  fake/look  exit 1\n":            true,
		"FAIL  cleanup real/full-everything\nPASS  fake drift\n": true,
	} {
		if got := failedStep(results); got != want {
			t.Errorf("%q: failed = %t, want %t", results, got, want)
		}
	}
}

func TestOneRunsFailedComparisonFailsTheRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	merge := func(id, verdict string) HardwareRecord {
		t.Helper()
		r := HardwareRecord{Landscape: "lab", APIVersion: "v1", Code: "code", Steps: orderedSteps{{stepWalkthroughs, "PASS"}, {stepFakeDrift, verdict}}}
		if err := mergeHardwareRecord(dir, "hardware.json", r, HardwareRun{ID: id, Covered: []string{id}, FakeDrift: verdict}); err != nil {
			t.Fatal(err)
		}
		var got HardwareRecord
		if err := readJSON(dir, "hardware.json", &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	for _, step := range []struct {
		id, verdict string
		runs        int
		passed      bool
	}{{"a", "PASS", 1, true}, {"b", "FAIL", 2, false}, {"c", "PASS", 3, false}, {"b", "PASS", 3, true}} {
		if got := merge(step.id, step.verdict); len(got.Runs) != step.runs || got.passedSteps() != step.passed {
			t.Errorf("after %s %s: %d runs, passed %t, want %d and %t", step.id, step.verdict, len(got.Runs), got.passedSteps(), step.runs, step.passed)
		}
	}
}

func TestJudgingAgainNeedsASavedRun(t *testing.T) {
	t.Parallel()
	repo := newTree(t)
	var out bytes.Buffer
	o := newOutput(&out, &out)
	for _, id := range []string{"../elsewhere", "rapi-hw-1/..", "", "rapi-hw-1"} {
		if err := judgeSavedRuns(t.Context(), o, repo, []string{id}); err == nil {
			t.Errorf("judged run %q", id)
		}
	}
	if err := judgeSavedRuns(t.Context(), o, repo, nil); err == nil {
		t.Error("judged a record that isn't there")
	}
	if _, err := os.Stat(filepath.Join(repo, realAPIDir)); err == nil {
		t.Error("a refused run left files")
	}
}
