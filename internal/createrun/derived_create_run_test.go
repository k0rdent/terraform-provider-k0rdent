//go:build darwin || linux || windows

package createrun

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReservationsFollowTheLeaseAndCreatePhase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := newTestRun(t, dir), newTestRun(t, dir)
	const endpoint = "https://api.example.test"
	const id = "tf-123"

	check := func(run *Run, endpoint, id string, wantDuplicate bool) {
		t.Helper()
		duplicate, err := run.ReservePlan(endpoint, id)
		if err != nil || duplicate != wantDuplicate {
			t.Fatalf("ReservePlan(%q, %q) = (%t, %v), want (%t, nil)", endpoint, id, duplicate, err, wantDuplicate)
		}
	}

	check(first, endpoint, id, false)
	check(second, endpoint, id, true)
	check(second, "https://other.example.test", id, false)
	check(second, endpoint, "tf-other", false)
	if err := second.ReleasePlan(endpoint, id); err != nil {
		t.Fatal(err)
	}
	check(second, endpoint, id, true)
	if err := first.ReleasePlan(endpoint, id); err != nil {
		t.Fatal(err)
	}
	check(first, endpoint, id, false)

	if err := first.lease.Close(); err != nil {
		t.Fatal(err)
	}
	check(second, endpoint, id, false)
}

func TestAConfirmedDeleteReleasesOnlyItsOwnCreation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	first, second := newTestRun(t, dir), newTestRun(t, dir)
	const endpoint = "https://api.example.test"
	const id = "tf-123"

	swap := func(run *Run, prior, next Creation, want bool) {
		t.Helper()
		swapped, err := run.SwapCreation(endpoint, id, prior, next)
		if err != nil || swapped != want {
			t.Fatalf("swap %v for %v = %t, %v, want %t", prior, next, swapped, err, want)
		}
	}

	var vacant Creation
	pending := Creation{Receipt: "first"}
	created := Creation{UID: "uid-first", Receipt: pending.Receipt}
	swap(first, vacant, pending, true)
	swap(first, pending, created, true)
	if err := first.lease.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := second.ReadCreation(endpoint, id)
	if err != nil || got != created {
		t.Fatalf("read from another provider = %v, %v, want %v", got, err, created)
	}

	later := Creation{Receipt: "second"}
	swap(second, vacant, later, false)
	swap(second, Creation{UID: created.UID, Receipt: "deposed"}, vacant, false)
	swap(second, created, vacant, true)
	swap(second, vacant, later, true)
	swap(first, created, vacant, false)
}

// Two providers of one CLI can plan and reserve the same derived ID at the
// same moment, each opening a slot that doesn't exist yet. Each call must
// answer, and exactly one of them gets the ID.
func TestProvidersRacingForANewSlotEachGetAnAnswer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runs := []*Run{newTestRun(t, dir), newTestRun(t, dir)}
	const endpoint = "https://api.example.test"
	for i := range 300 {
		id := fmt.Sprintf("tf-%d", i)
		planned, planErr := race(runs, func(run *Run) (bool, error) {
			duplicate, err := run.ReservePlan(endpoint, id)
			return !duplicate, err
		})
		reserved, reserveErr := race(runs, func(run *Run) (bool, error) {
			return run.SwapCreation(endpoint, id, Creation{}, Creation{Receipt: run.lease.Name()})
		})
		if err := errors.Join(planErr, reserveErr); err != nil || planned != 1 || reserved != 1 {
			t.Fatalf("%s: %d providers planned it and %d reserved it, want 1 each: %v", id, planned, reserved, err)
		}
	}
}

// An apply starts a new provider, which plans every resource again at the same
// time. The slots still name the provider that made the plan and exited, so
// all of those calls check the same lease. Different IDs are never duplicates.
// formal/CreateReservation.tla covers the same overlap in Probe.
func TestReplanningDistinctIDsAtOnceFindsNoDuplicate(t *testing.T) {
	t.Parallel()
	const endpoint = "https://api.example.test"
	const rounds, ids = 100, 8
	var refused atomic.Int64
	for range rounds {
		dir := t.TempDir()
		planner := newTestRun(t, dir)
		for i := range ids {
			reservePlan(t, planner, endpoint, fmt.Sprintf("tf-%d", i), false)
		}
		closeLease(t, planner)
		applier := newTestRun(t, dir)
		var wg sync.WaitGroup
		for i := range ids {
			wg.Go(func() {
				duplicate, err := applier.ReservePlan(endpoint, fmt.Sprintf("tf-%d", i))
				if err != nil {
					t.Error(err)
				}
				if duplicate {
					refused.Add(1)
				}
			})
		}
		wg.Wait()
		closeLease(t, applier)
	}
	if n := refused.Load(); n > 0 {
		t.Fatalf("%d of %d distinct IDs were refused as duplicates", n, rounds*ids)
	}
}

func TestACheckInProgressDoesNotMakeAnExitedProviderLookLive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const endpoint = "https://api.example.test"
	planner := newTestRun(t, dir)
	reservePlan(t, planner, endpoint, "tf-1", false)
	closeLease(t, planner)

	applier := newTestRun(t, dir)
	check := holdLeaseCheck(t, planner, false)
	reservePlan(t, applier, endpoint, "tf-1", false)
	closeCheck(t, check)
	reservePlan(t, newTestRun(t, dir), endpoint, "tf-1", true)
}

// The same ID planned twice at once stays a duplicate when the slot still
// names an exited provider.
func TestReplanningOneIDAtOnceLetsOneCallHaveIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const endpoint = "https://api.example.test"
	for i := range 200 {
		id := fmt.Sprintf("tf-%d", i)
		planner := newTestRun(t, dir)
		reservePlan(t, planner, endpoint, id, false)
		closeLease(t, planner)

		one, two := newTestRun(t, dir), newTestRun(t, dir)
		planned, err := race([]*Run{one, one, two, two}, func(run *Run) (bool, error) {
			duplicate, err := run.ReservePlan(endpoint, id)
			return !duplicate, err
		})
		if err != nil || planned != 1 {
			t.Fatalf("%s: %d of 4 calls planned it, want 1: %v", id, planned, err)
		}
		closeLease(t, one)
		closeLease(t, two)
	}
}

func TestEveryConcurrentCheckSeesALiveProvider(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	live := newTestRun(t, dir)
	root := openTestRoot(t, dir)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				active, err := createLeaseActive(root, filepath.Base(live.lease.Name()))
				if err != nil || !active {
					t.Errorf("a live provider's lease = (%t, %v), want (true, nil)", active, err)
					return
				}
			}
		})
	}
	wg.Wait()
}

// Cleanup can check a lease file after a starting provider creates it and
// before that provider locks it.
func TestAStartingProviderTakesItsLeaseAfterACheck(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lease, err := os.CreateTemp(dir, "provider-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lease.Close() })
	starting := &Run{dir: dir, lease: lease}
	check := holdLeaseCheck(t, starting, false)

	locked := make(chan error, 1)
	go func() { locked <- lockCreateFile(lease) }()
	select {
	case err := <-locked:
		t.Fatalf("the provider took its lease during a check: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	closeCheck(t, check)
	if err := <-locked; err != nil {
		t.Fatalf("the provider couldn't take its lease after a check: %v", err)
	}
	closeCheck(t, holdLeaseCheck(t, starting, true))
}

func reservePlan(t *testing.T, run *Run, endpoint, id string, wantDuplicate bool) {
	t.Helper()
	duplicate, err := run.ReservePlan(endpoint, id)
	if err != nil || duplicate != wantDuplicate {
		t.Fatalf("ReservePlan(%q, %q) = (%t, %v), want (%t, nil)", endpoint, id, duplicate, err, wantDuplicate)
	}
}

// holdLeaseCheck checks a run's lease and stops before the check ends.
func holdLeaseCheck(t *testing.T, run *Run, wantLive bool) *os.File {
	t.Helper()
	check, live, err := checkCreateLease(openTestRoot(t, run.dir), filepath.Base(run.lease.Name()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = check.Close() })
	if live != wantLive {
		t.Fatalf("lease check = %t, want %t", live, wantLive)
	}
	return check
}

func openTestRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return root
}

func closeLease(t *testing.T, run *Run) {
	t.Helper()
	closeCheck(t, run.lease)
}

func closeCheck(t *testing.T, file *os.File) {
	t.Helper()
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// race runs call for every run at once and counts the calls that won.
func race(runs []*Run, call func(*Run) (bool, error)) (int, error) {
	start := make(chan struct{})
	type result struct {
		won bool
		err error
	}
	results := make(chan result, len(runs))
	for _, run := range runs {
		go func() {
			<-start
			won, err := call(run)
			results <- result{won, err}
		}()
	}
	close(start)
	wins, errs := 0, []error{}
	for range runs {
		r := <-results
		if r.won {
			wins++
		}
		errs = append(errs, r.err)
	}
	return wins, errors.Join(errs...)
}

func newTestRun(t *testing.T, dir string) *Run {
	t.Helper()
	lease, err := os.CreateTemp(dir, "provider-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lease.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
	})
	if err := lockCreateFile(lease); err != nil {
		t.Fatal(err)
	}
	return &Run{dir: dir, lease: lease}
}
