package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// stoppedCreateReadLimit is shorter than interruptedReadLimit, because the
// wait for the create's answer already took up to 5 of the 7.5 seconds that a
// cancelled CI job leaves for the apply to save its state.
const stoppedCreateReadLimit = time.Second

// send sends the create and remembers an answer that leaves its outcome open.
func (s *createSubmission) send(ctx context.Context) createAnswer {
	a := s.c.send(ctx)
	if s.leavesOpen(a) {
		s.open = &a
	}
	return a
}

// leavesOpen reports whether the create behind a may have made an object that
// the answer doesn't identify.
func (s *createSubmission) leavesOpen(a createAnswer) bool {
	switch status := statusOf(a.resp); {
	case a.rejected != nil:
		return false
	case createSucceeded(a):
		return a.id == "" || a.uid == "" && a.id == s.c.key.id
	case a.err != nil:
		return !createNeverSent(a.err)
	case status == http.StatusConflict:
		return true // The object in the way can be this create's own.
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return true
	default:
		apiErr, ok := errors.AsType[*k0rdent.APIError](responseError(a.resp, a.body))
		return ok && apiErr.LastIncompleteAttempt != 0
	}
}

// lookAfterStop is where every create passes that was stopped, or whose time
// ran out, before it knew what became of a request it sent. It reads the
// create's ID once more. An object that this create provably made is then
// recorded, so the next apply neither refuses it nor makes a second one.
// Without one, end stays as it was.
func (s *createSubmission) lookAfterStop(ctx context.Context, end createEnd) createEnd {
	limit := 30 * time.Second
	if interruptedRun(runOf(ctx)) {
		limit = stoppedCreateReadLimit
	}
	until := time.Now().Add(limit)
	readCtx, cancel := outliveOperation(ctx, limit)
	defer cancel()
	l := s.c.lookup(readCtx, s.c.key.id)
	if l.found && !l.failed() {
		// The read answers what the errors so far left open.
		s.diags = s.diags.Warnings()
		end, _ = ended(s.claim(l, s.open.became(), *s.open))
		if end.outcome == createDone {
			end.made.lookUntil = until
		}
		return end
	}
	if s.unclear != nil {
		s.diags = s.diags.Warnings()
		s.unconfirmed(s.unclear, &l)
	}
	return end
}

// became says how an answer left the create open, after "The create".
func (a createAnswer) became() string {
	switch {
	case createSucceeded(a) && a.uid != "":
		return "answered without the resource ID"
	case createSucceeded(a):
		return "answered without a resource UID"
	case a.err != nil:
		return "lost its answer"
	}
	return fmt.Sprintf("answered %d", statusOf(a.resp))
}

// keptAtStop reports whether an object that an earlier run can have made gets a
// row though the run ended before it settled. matches reads the object and
// compares it with the configuration. One that has other settings or has failed
// isn't recorded, because the next plan would replace it.
//
// The row has to stay untainted: with a durable token the next apply finds the
// object without a row, and a tainted one would be replaced.
func (m createdAs) keptAtStop(ctx context.Context, keep bool, matches func(context.Context) bool) bool {
	if m.lookUntil.IsZero() || !keep && !interruptedRun(ctx) {
		return false
	}
	readCtx, cancel := outliveOperation(ctx, time.Until(m.lookUntil))
	defer cancel()
	return matches(readCtx)
}

// takeForCreate reserves a proven UID against concurrent deletion. Allow the
// local alias reservation to finish after the operation stops, even when the
// readback has used its entire budget. API requests retain the operation context.
func (t *takeovers) takeForCreate(ctx context.Context, uid string, private privateWriter, diags *diag.Diagnostics) bool {
	reserve, release := createReservationContext(ctx)
	defer release()
	return t.take(reserve, uid, private, diags)
}

func createReservationContext(ctx context.Context) (context.Context, func()) {
	reserve, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		time.AfterFunc(time.Second, cancel)
	})
	return reserve, func() {
		stop()
		cancel()
	}
}

func (f createFinish[M]) matchesAtStop(made createdAs) func(context.Context) bool {
	return func(ctx context.Context) bool {
		got, differs, failed := f.claimed(ctx, made)
		return !failed.HasError() && !differs.HasError() && keepableState(got.scoped().settlement.name)
	}
}
