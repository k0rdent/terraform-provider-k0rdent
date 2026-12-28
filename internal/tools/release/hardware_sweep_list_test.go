package main

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// The sweep only trusts a list that names its own run and endpoint, so the
// runner writes that before the first child, and every child gets the name.
func TestTheRunnerBindsTheSweepsListToItsRun(t *testing.T) {
	d, _ := evidenceDriver(t)
	run, list := d.do[realapi.HardwareSweepRun], d.do[realapi.HardwareSweepNames]
	evidenceMake(t, d, "#!/bin/sh\necho \"$2 $HARDWARE_SWEEP_RUN\" >>$RELEASE_PROOF_DIR/children\ncp $HARDWARE_SWEEP_NAMES $RELEASE_PROOF_DIR/seen\nexit 1\n")
	if err := d.runRequiredSet(t.Context()); err == nil {
		t.Fatal("the failing snapshot didn't stop the run")
	}
	if got := strings.TrimSpace(string(readFile(t, filepath.Join(d.directory, "children")))); run == "" || got != "sweep "+run {
		t.Errorf("the first child was called as %q, want the sweep with the run %q", got, run)
	}
	if _, err := realapi.ReadHardwareSweep(filepath.Join(d.directory, "seen"), run, d.do["K0RDENT_ENDPOINT"]); err != nil {
		t.Errorf("the first child got a list that a sweep refuses: %v", err)
	}
	if _, err := realapi.ReadHardwareSweep(list, "another-run", d.do["K0RDENT_ENDPOINT"]); err == nil {
		t.Error("another run's sweep accepts the list")
	}
}

// A run keeps its name across a resume. A new run in the same directory gets
// another one, so it can't take an old list for its own.
func TestTheSweepsRunIsSavedWithItsProgress(t *testing.T) {
	d, _ := evidenceDriver(t)
	first := d.do[realapi.HardwareSweepRun]
	again := func() (*hardwareReleaseDriver, error) {
		next, err := newHardwareReleaseDriver(maps.Clone(d.do), io.Discard)
		if err != nil {
			return nil, err
		}
		return next, next.chooseSet([]string{hardwareTerraform, "tofu/1.13.11"})
	}
	fresh, err := again()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 || fresh.do[realapi.HardwareSweepRun] == first {
		t.Errorf("two new runs are called %q and %q", first, fresh.do[realapi.HardwareSweepRun])
	}
	evidenceMake(t, d, "#!/bin/sh\nexit 1\n")
	if err = d.runRequiredSet(t.Context()); err == nil {
		t.Fatal("the failing snapshot didn't stop the run")
	}
	resumed, err := again()
	if err != nil {
		t.Fatal(err)
	}
	if got := resumed.do[realapi.HardwareSweepRun]; got != first {
		t.Errorf("the resumed run is called %q, want %q", got, first)
	}
	if err = resumed.loadProgress(); err != nil {
		t.Errorf("the saved progress was refused: %v", err)
	}
	d.progress.SweepRun = ""
	if err = writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	if resumed, err = again(); err != nil {
		t.Fatal(err)
	}
	if err = resumed.loadProgress(); err == nil || !strings.Contains(err.Error(), "which run its list") {
		t.Errorf("progress without its run's name was accepted: %v", err)
	}
}

// A killed runner leaves clusters behind. The resume deletes them before any
// other child runs, and then waits until the quota has let go of them.
func TestAResumeCleansUpFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		stub, list string
		calls      int
		says       string
	}{
		"swept":           {stub: "exit 0", calls: 1},
		"the sweep fails": {stub: "exit 1", calls: 1, says: "delete what the earlier attempt left"},
		"another list":    {stub: "exit 0", list: "run\tanother\thttps://h\n", says: "read what the earlier attempt created"},
	} {
		t.Run(name, func(t *testing.T) {
			d, s := evidenceDriver(t)
			path := d.do[realapi.HardwareSweepNames]
			if err := realapi.StartHardwareSweep(path, d.do[realapi.HardwareSweepRun], d.do["K0RDENT_ENDPOINT"]); err != nil {
				t.Fatal(err)
			}
			if tc.list != "" {
				if err := os.WriteFile(path, []byte(tc.list), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			d.progress.Receipt.Steps = passedRows(d.steps[:1])
			if err := writeHardwareJSON(filepath.Join(s.proof, hardwareProgressFile), d.progress); err != nil {
				t.Fatal(err)
			}
			d.do["FROM"] = stepUpgrade
			evidenceMake(t, d, "#!/bin/sh\necho \"$*\" >>$RELEASE_PROOF_DIR/children\n"+tc.stub+"\n")
			// This environment names no organization, so nobody can say when the
			// earlier servers are off the quota.
			err := d.runRequiredSet(t.Context())
			var calls []string
			if raw, readErr := os.ReadFile(filepath.Join(s.proof, "children")); readErr == nil {
				calls = strings.Split(strings.TrimSpace(string(raw)), "\n")
			}
			if tc.says != "" {
				if err == nil || !strings.Contains(err.Error(), tc.says) || len(calls) != tc.calls {
					t.Errorf("the resume returned %v after %q, want %q", err, calls, tc.says)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "must be organization and project IDs") {
				t.Errorf("the resume ended with %v, want the wait for the earlier servers to fail", err)
			}
			if len(calls) == 0 || !strings.Contains(calls[0], " sweep ") || strings.Contains(calls[0], "SWEEP_SNAPSHOT") {
				t.Errorf("the resume started with %q, want the sweep", calls)
			}
			for _, call := range calls {
				if !strings.Contains(call, " sweep ") {
					t.Errorf("%q ran before the earlier servers were off the quota", call)
				}
			}
		})
	}
}

func TestCleanupDropsInheritedSnapshot(t *testing.T) {
	d, _ := evidenceDriver(t)
	d.do["SWEEP_SNAPSHOT"] = "1"
	for _, key := range []string{"MAKEFLAGS", "MFLAGS", "GNUMAKEFLAGS"} {
		d.do[key] = "SWEEP_SNAPSHOT=1"
	}
	evidenceMake(t, d, `#!/bin/sh
echo "$SWEEP_SNAPSHOT$MAKEFLAGS$MFLAGS$GNUMAKEFLAGS $*" >>"$RELEASE_PROOF_DIR/children"
`)
	if err := d.recordWhatIsThere(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := d.sweep(t.Context(), releaseStep{hardwareTerraform, stepSweep}); err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSuffix(string(readFile(t, filepath.Join(d.directory, "children"))), "\n"), "\n")
	if len(calls) != 2 || !strings.Contains(calls[0], "SWEEP_SNAPSHOT=1") || !strings.HasPrefix(calls[1], " ") || strings.Contains(calls[1], "SWEEP_SNAPSHOT") {
		t.Errorf("only the initial inventory should set SWEEP_SNAPSHOT, got %q", calls)
	}
}
