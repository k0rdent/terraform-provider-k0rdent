//go:build darwin || linux

package createrun

import (
	"fmt"
	"os"
	"testing"
)

// TestAKilledRunLeavesNothingForTheNextOne replays the KillCLI traces of
// formal/CreateReservation.tla that stop after the creating slot was written:
// the next CLI process gets the same PID, and its create isn't refused.
func TestAKilledRunLeavesNothingForTheNextOne(t *testing.T) {
	for _, orphan := range []bool{false, true} {
		t.Run(fmt.Sprintf("provider-outlives-cli=%t", orphan), func(t *testing.T) {
			t.Setenv("TF_DATA_DIR", t.TempDir())
			parent, err := openCreateRunParent()
			mustDo(t, err)
			host, err := createRunHost()
			mustDo(t, err)
			pid := os.Getppid()
			killedDir, err := createRunDir(parent, createRunName(os.Getuid(), pid, "killed"), createRunOwner{PID: pid, Start: "killed", Host: host})
			mustDo(t, err)
			killed := newTestRun(t, killedDir)
			_, err = killed.ReservePlan("endpoint", "tf-1")
			mustDo(t, err)
			swapped, err := killed.SwapCreation("endpoint", "tf-1", Creation{}, Creation{Receipt: "killed"})
			if err != nil || !swapped {
				t.Fatalf("the killed run's reservation: swapped %t, error %v", swapped, err)
			}
			if !orphan {
				mustDo(t, killed.lease.Close())
			}

			next, err := Open()
			mustDo(t, err)
			t.Cleanup(func() { mustDo(t, next.Close()) })
			if duplicate, err := next.ReservePlan("endpoint", "tf-1"); err != nil || duplicate {
				t.Errorf("the next run's plan: duplicate %t, error %v", duplicate, err)
			}
			if swapped, err := next.SwapCreation("endpoint", "tf-1", Creation{}, Creation{Receipt: "next"}); err != nil || !swapped {
				t.Errorf("the next run's create: swapped %t, error %v", swapped, err)
			}
			if _, err := os.Stat(killedDir); os.IsNotExist(err) == orphan {
				t.Errorf("the killed run's directory: %v, with its provider alive: %t", err, orphan)
			}
		})
	}
}

// TestADeletedRunDirectoryStopsTheCreate replays DeleteFiles before Acquire:
// a provider that already opened the run must not create without a reservation.
func TestADeletedRunDirectoryStopsTheCreate(t *testing.T) {
	t.Setenv("TF_DATA_DIR", t.TempDir())
	run, err := Open()
	mustDo(t, err)
	t.Cleanup(func() { mustDo(t, run.Close()) })
	mustDo(t, os.RemoveAll(run.dir))
	if swapped, err := run.SwapCreation("endpoint", "tf-1", Creation{}, Creation{Receipt: "r"}); err == nil || swapped {
		t.Errorf("SwapCreation without its directory: swapped %t, error %v, want an error", swapped, err)
	}
}
