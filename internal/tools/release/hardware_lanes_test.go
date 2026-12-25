package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// laneRecorder holds each case until want of them have run at once.
type laneRecorder struct {
	mu                sync.Mutex
	want              int
	full              chan struct{}
	started           []string
	running, together int
	overlapped        []string
	fail              map[string]bool
}

func newLaneRecorder(want int, fail ...string) *laneRecorder {
	l := &laneRecorder{want: want, full: make(chan struct{}), fail: map[string]bool{}}
	for _, name := range fail {
		l.fail[name] = true
	}
	return l
}

func (l *laneRecorder) run(name string) error {
	l.mu.Lock()
	l.started = append(l.started, name)
	l.running++
	l.together = max(l.together, l.running)
	if l.running > 1 && !slices.Contains(oneClusterCases, name) {
		l.overlapped = append(l.overlapped, name)
	}
	if l.running == l.want {
		l.want = 0
		close(l.full)
	}
	l.mu.Unlock()
	select {
	case <-l.full:
	case <-time.After(5 * time.Second):
		return errors.New("the other lanes never started")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.running--
	if l.fail[name] {
		return errors.New("the server never got ready")
	}
	return nil
}

func laneDriver(t *testing.T) *hardwareReleaseDriver {
	t.Helper()
	return &hardwareReleaseDriver{directory: t.TempDir(), report: &lockedWriter{w: new(bytes.Buffer)},
		progress: hardwareProgress{Cases: map[string][]string{}}}
}

func TestHardwareLanesRunOnlyOneClusterCasesTogether(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{stepPipelineRecovery, stepPipelineTokens} {
		d, seen := laneDriver(t), newLaneRecorder(3)
		cases := hardwarePipelineCases(stage)
		if err := d.runCases(t.Context(), releaseStep{hardwareTerraform, stage}, cases, 3, seen.run); err != nil {
			t.Fatal(err)
		}
		if seen.together != 3 || len(seen.overlapped) != 0 {
			t.Errorf("%s ran %d cases at once, want 3, and ran %v beside another case", stage, seen.together, seen.overlapped)
		}
		slices.Sort(seen.started)
		if want := slices.Sorted(slices.Values(cases)); !slices.Equal(seen.started, want) {
			t.Errorf("%s ran %v, want each of %v once", stage, seen.started, want)
		}
	}
}

func TestHardwareResumeRepeatsOnlyWhatDidNotPass(t *testing.T) {
	t.Parallel()
	step := releaseStep{hardwareTerraform, stepPipelineTokens}
	cases := hardwarePipelineCases(stepPipelineTokens)
	bad := pipelineTestPrefix + "LeaveAReusedNameAlone"
	d, first := laneDriver(t), newLaneRecorder(3, bad)
	err := d.runCases(t.Context(), step, cases, 3, first.run)
	if err == nil || !strings.Contains(err.Error(), bad) {
		t.Fatalf("the failed case was lost: %v", err)
	}
	var saved hardwareProgress
	if decodeErr := json.Unmarshal(readFile(t, filepath.Join(d.directory, hardwareProgressFile)), &saved); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	passed := saved.Cases[stageName(step)]
	if slices.Contains(passed, bad) || len(passed) != len(first.started)-1 {
		t.Fatalf("saved %v as passed out of %v", passed, first.started)
	}

	resumed, second := laneDriver(t), newLaneRecorder(1)
	resumed.progress = saved
	if err := resumed.runCases(t.Context(), step, cases, 3, second.run); err != nil {
		t.Fatal(err)
	}
	for _, name := range cases {
		if slices.Contains(passed, name) == slices.Contains(second.started, name) {
			t.Errorf("%s: passed before = %t, ran again = %t", name, slices.Contains(passed, name), slices.Contains(second.started, name))
		}
	}
	if left := resumed.progress.Cases[stageName(step)]; len(left) != 0 {
		t.Errorf("a passed stage still lists cases %v, so a later full run would skip them", left)
	}
}

func TestHardwareLanesStayWithinTheFreeNodes(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	d.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":0}}`
	for raw, want := range map[string]int{"": 1, "1": 1, "2": 2, "9": 3} {
		d.do[hardwarePipelineLanes] = raw
		if got, err := d.pipelineLanes(t.Context()); err != nil || got != want {
			t.Errorf("%q lanes on 3 free nodes = %d, %v, want %d", raw, got, err, want)
		}
	}
	d.do["ACC_REAL_PIPELINE_NODE_POOL"] = `{"workers":{"node_count":1}}`
	if got, err := d.pipelineLanes(t.Context()); err != nil || got != 1 {
		t.Errorf("clusters of two nodes on 3 free nodes = %d lanes, %v, want 1", got, err)
	}
	for _, raw := range []string{"0", "-1", "three"} {
		d.do[hardwarePipelineLanes] = raw
		if _, err := d.pipelineLanes(t.Context()); err == nil {
			t.Errorf("accepted %q lanes", raw)
		}
	}
}

func TestOneClusterCasesAreReleaseCases(t *testing.T) {
	t.Parallel()
	all := hardwarePipelineCases(stepPipeline)
	for _, name := range oneClusterCases {
		if !slices.Contains(all, name) {
			t.Errorf("%s isn't a release case", name)
		}
	}
	for _, name := range []string{"KilledUpdate", "UnansweredWrite", "ScalesAnEmptyPoolUpAndBackToZero", "TakenIDSecondState"} {
		if slices.Contains(oneClusterCases, pipelineTestPrefix+name) {
			t.Errorf("%s needs more than one node and can't share the landscape", name)
		}
	}
}
