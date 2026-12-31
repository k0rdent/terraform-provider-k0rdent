package provider

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

// undatedFailure is a failed cluster of an earlier run. The platform doesn't
// show when it failed, and `timeouts.create` is far shorter than the window.
func undatedFailure(t *testing.T) *ownedWorld {
	t.Helper()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
	w.window = time.Hour
	w.createsWithin("1s")
	w.p.showAs(w.uid, func(o map[string]any) {
		if op, ok := o["operation"].(map[string]any); ok {
			delete(op, "completedAt")
		}
	})
	return w
}

// pastTheTimeout calls act on the first cluster read 2 seconds into an apply.
func (w *ownedWorld) pastTheTimeout(act func()) {
	w.between = func() {
		began, acted := time.Now(), false
		w.p.gate = func(path string) {
			if path == w.path() && !acted && time.Since(began) > 2*time.Second {
				acted = true
				act()
			}
		}
	}
}

func TestAnUndatedFailureThatComesBackPastTheTimeoutIsTakenOver(t *testing.T) {
	t.Parallel()
	w := undatedFailure(t)
	w.pastTheTimeout(w.comesBack)
	if done := w.step(); done.failed() || w.sent() != "" || done.row == nil || done.row.tainted {
		t.Fatalf("want the recovered cluster in state, sent %q and left %+v: %q %q", w.sent(), done.row, done.planErrs, done.applyErrs)
	}
	w.between = nil
	w.p.openGate()
	w.keeps(w.uid)
	w.hasNothingToDo()
}

func TestAnInterruptEndsTheWaitForAnUndatedFailure(t *testing.T) {
	t.Parallel()
	w := undatedFailure(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var stopped time.Time
	w.pastTheTimeout(func() {
		stopped = time.Now()
		stop()
	})
	w.p.forget()
	done := w.core().apply(ctx, nil)
	if stopped.IsZero() || time.Since(stopped) > 10*time.Second {
		t.Fatalf("the apply ended %s after the interrupt", time.Since(stopped))
	}
	if len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
		t.Fatalf("want an error and no row, sent %q and left %+v: %q", w.sent(), done.row, done.applyErrs)
	}
	containsAll(t, "the error", strings.Join(done.applyErrs, "\n"), "Could not finish taking over the cluster", "No state was recorded")
	w.keeps(w.uid)
}

func TestAKeptUndatedFailureStopsAtTheTimeout(t *testing.T) {
	t.Parallel()
	w := undatedFailure(t)
	w.set(map[string]any{"on_failed": failedKept})
	began := time.Now()
	done := w.step()
	if took := time.Since(began); took > 20*time.Second || done.row == nil || w.sent() != "" {
		t.Fatalf("the apply took %s, sent %q and left %+v: %q %q", took, w.sent(), done.row, done.planErrs, done.applyErrs)
	}
	w.keeps(w.uid)
}

const waitedLonger = "The apply waited longer than `timeouts.create`"

// The platform dates this failure inside the window, so a later apply can tell
// when the window is over and this one stops at the timeout.
func TestADatedFailureInsideTheWindowStopsAtTheTimeout(t *testing.T) {
	t.Parallel()
	w := start(t, ownership.Cluster, ownership.NoRow, ownership.FailedCreate, ownership.TokenProof)
	w.window = 15 * time.Second
	w.createsWithin("1s")
	failedAt := time.Now().UTC().Format(time.RFC3339Nano)
	w.p.showAs(w.uid, func(o map[string]any) {
		if op, ok := o["operation"].(map[string]any); ok {
			op["completedAt"] = failedAt
		}
	})
	done := w.step()
	if len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
		t.Fatalf("want an error and no row, sent %q and left %+v: %q", w.sent(), done.row, done.applyErrs)
	}
	containsAll(t, "the error", strings.Join(done.applyErrs, "\n"), "Could not finish taking over the cluster", "No state was recorded")
	if warned := strings.Join(done.applyWarn, "\n"); strings.Contains(warned, waitedLonger) {
		t.Errorf("a dated failure got the extra wait: %s", warned)
	}
	w.keeps(w.uid)
}

func TestAnInterruptBeforeTheTimeoutStartsNoExtraWait(t *testing.T) {
	t.Parallel()
	w := undatedFailure(t)
	w.createsWithin("10m")
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	interrupted := false
	w.pastTheTimeout(func() {
		interrupted = true
		stop()
	})
	done := w.core().apply(ctx, nil)
	if !interrupted || len(done.applyErrs) == 0 || done.row != nil || w.sent() != "" {
		t.Fatalf("want an interrupted apply with an error and no row, sent %q and left %+v: %q", w.sent(), done.row, done.applyErrs)
	}
	if warned := strings.Join(done.applyWarn, "\n"); strings.Contains(warned, waitedLonger) {
		t.Errorf("an interrupted apply went into the extra wait: %s", warned)
	}
	w.keeps(w.uid)
}
