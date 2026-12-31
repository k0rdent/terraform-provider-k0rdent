package provider

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const createAttempts = 3

func (s *createSubmission) recoverUnidentifiedReceipt(ctx context.Context, a createAnswer) (createEnd, bool) {
	l := createLookup{err: ctx.Err()}
	if l.err == nil {
		l = s.awaitVisible(ctx)
	}
	why, missing := "answered without a resource UID", "resource UID in the create's answer"
	if a.uid != "" {
		why, missing = "answered without the resource ID", "resource ID in the create's answer"
	}
	if a.resp != nil {
		a.err = answeredWithout(a.resp, missing)
	}
	if l.found && !l.failed() && l.uid != "" {
		// Apply the same ownership rule as for a lost create answer.
		return ended(s.claim(l, why, a))
	}
	if !createAdmitted(a) && s.mayResend(ctx, l) {
		return s.resendUnseen(ctx, a)
	}
	return s.reportUnidentifiedReceipt(l, why)
}

func (s *createSubmission) reportUnidentifiedReceipt(l createLookup, why string) (createEnd, bool) {
	c := s.c
	id := c.key.id
	detail := fmt.Sprintf("The create for %s %q %s.", c.kind, id, why)
	switch {
	case l.failed():
		detail += " Reading it back failed: " + lookupErrorText(l)
	case l.found:
		detail += " Reading it back found an object without a platform UID: the lookup returned no UID."
	case s.unanswered != nil:
		detail += " Reading it back found no object. The provider sent the create more than once. The first one got no usable answer either: " + s.unanswered.Error()
	default:
		detail += " The platform accepted the request but the lookup found no object. The provider did not send another create."
	}
	detail += " Nothing is recorded in state.\n\n"
	detail += fmt.Sprintf("Look for %s. %s", c.at(id), c.adoptAdvice(l.uid))
	s.diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
	return s.failed()
}

func (s *createSubmission) lostAnswer(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	unsent := createNeverSent(a.err)
	if ctx.Err() != nil {
		return s.unconfirmed(a.err, nil)
	}
	look := s.awaitVisible
	if unsent {
		look = func(ctx context.Context) createLookup { return c.lookup(ctx, c.key.id) }
	}
	l := look(ctx)
	switch {
	case l.found && !l.failed():
		return ended(s.claim(l, "lost its answer", a))
	case unsent && l.absent():
		return s.resendUnsent(ctx, a)
	case !unsent && s.mayResend(ctx, l):
		return s.resendUnseen(ctx, a)
	}
	return s.unconfirmed(a.err, &l)
}

// mayResend reports whether a create that may have been accepted can be sent
// once more after l, the last of the reads that looked for it. The kinds that
// are created here carry the ID they're created under, and the platform refuses
// a second object with it, so at most one of the two sends makes something.
func (s *createSubmission) mayResend(ctx context.Context, l createLookup) bool {
	return s.unanswered == nil && ctx.Err() == nil && l.absent()
}

func (s *createSubmission) resendUnseen(ctx context.Context, a createAnswer) (createEnd, bool) {
	s.unanswered = a.err
	tflog.Info(ctx, "the create's answer was lost and its id still reads as absent, so sending it once more",
		map[string]any{"id": s.c.key.id, nameError: redactDiagnosticText(a.err.Error())})
	return createEnd{}, false
}

// resendRefused handles a second send that didn't succeed. The first one can
// have landed since the last read. The platform then refuses the second for the
// ID, or for what the first one took, such as quota.
func (s *createSubmission) resendRefused(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	refusal := cmp.Or(a.rejected, a.err)
	if refusal == nil {
		refusal = responseError(a.resp, a.body)
	}
	if ctx.Err() != nil {
		return s.unconfirmed(refusal, nil)
	}
	// Record the refusal time and check for capacity freed by a delete before
	// looking for the object. The lookup can outlast the retry window.
	refused := time.Now()
	roomIn, room := c.freed.owed(a.resp, a.body)
	l := s.awaitVisible(ctx)
	switch {
	case l.found && !l.failed() && c.proof(c.key.id, l) == "" && a.conflicted():
		return s.conflict(ctx, a, l)
	case l.found && !l.failed():
		return ended(s.claim(l, "lost its answer", a))
	case ctx.Err() != nil || !l.absent():
	case createNeverSent(a.err):
		return s.resendUnsent(ctx, a)
	case roomIn > 0:
		c.freed.lookedMeanwhile(room, refused)
		return createEnd{}, false
	default:
		return s.retryRefusedConflict(ctx, a, l, refusal)
	}
	return s.unconfirmed(refusal, &l)
}

// retryRefusedConflict can retry a conflicting second send after the lookup found no object.
func (s *createSubmission) retryRefusedConflict(ctx context.Context, a createAnswer, l createLookup, refusal error) (createEnd, bool) {
	c := s.c
	switch {
	case a.conflicted() && c.lostRace(a) && s.raced+1 < createAttempts:
		return s.resendAfterRace(ctx, a)
	case a.conflicted():
		again, waitErr := c.busy.afterConflict(ctx, a.resp, a.body)
		if again {
			return createEnd{}, false
		}
		if waitErr != nil {
			refusal = stillBusy{error: refusal, wait: waitErr}
		}
	}
	return s.unconfirmed(refusal, &l)
}

func (s *createSubmission) resendUnsent(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	s.lost++
	if s.lost >= createAttempts {
		if s.unanswered != nil {
			return s.unconfirmed(a.err, &createLookup{})
		}
		addAPIError(&s.diags, c.what, nil, nil, a.err)
		return s.failed()
	}
	tflog.Info(ctx, "the create never reached the platform and the id reads as absent, so sending it again",
		map[string]any{"id": c.key.id, nameAttempt: s.lost + 1, nameError: redactDiagnosticText(a.err.Error())})
	return createEnd{}, false
}

func (s *createSubmission) conflict(ctx context.Context, a createAnswer, l createLookup) (createEnd, bool) {
	c := s.c
	switch {
	case l.failed():
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return s.failed()
	case l.found && c.proof(c.key.id, l) != "":
		return ended(s.claim(l, createConflictWhy, a))
	case !l.found && c.lostRace(a) && s.raced+1 < createAttempts:
		return s.resendAfterRace(ctx, a)
	}
	// What holds the id may be on its way out, so busy reads it before the 409 is reported as a name in use.
	switch again, waitErr := c.busy.afterConflict(ctx, a.resp, a.body); {
	case again:
		return createEnd{}, false
	case waitErr != nil:
		c.busy.report(&s.diags, c.what, a.resp, a.body, waitErr)
		return s.failed()
	case l.found:
		return ended(s.claim(l, createConflictWhy, a))
	}
	if again, stopped := s.resendOnceFreed(ctx, a); again || stopped {
		return createEnd{}, stopped
	}
	if c.conflictAdvice != nil {
		c.conflictAdvice(ctx, &s.diags)
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	return s.failed()
}

// resendOnceFreed waits out a refusal that a delete of this run is about to
// resolve. stopped means the wait was cut off, and the refusal is reported.
func (s *createSubmission) resendOnceFreed(ctx context.Context, a createAnswer) (again, stopped bool) {
	again, waitErr := s.c.freed.after(ctx, a.resp, a.body)
	if waitErr == nil {
		return again, false
	}
	var refused diag.Diagnostics
	addAPIError(&refused, s.c.what, a.resp, a.body, nil)
	s.diags.Append(explained(refused, redactDiagnosticText(waitErr.Error()))...)
	return false, true
}

func (s *createSubmission) resendAfterRace(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	s.raced++
	if err := c.pause(ctx, s.raced-1); err != nil {
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		return s.failed()
	}
	tflog.Info(ctx, "the create lost a race and made nothing, so it's sent again",
		withRequestID(map[string]any{"id": c.key.id, nameAttempt: s.raced + 1}, a.resp, a.body))
	return createEnd{}, false
}

func (s *createSubmission) gateway(ctx context.Context, a createAnswer, status int) (createEnd, bool) {
	c := s.c
	if named := c.namedOnTimeout(a); named != "" {
		return s.namedTimeout(ctx, a, status, named)
	}
	l := s.awaitVisible(ctx)
	if l.found {
		return ended(s.claim(l, fmt.Sprintf("answered %d", status), a))
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	if l.failed() {
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return s.failed()
	}
	return s.failed()
}

// A 504 that names the ID names no UID, so like an ID-only receipt it binds
// only what a read proves is this create's. A read before the wait may not
// find it yet; createFinish then reads it again after the wait (proveAfterWait).
// The ID is the one the create sent, so with a durable token the object can
// still be an earlier run's.
func (s *createSubmission) namedTimeout(ctx context.Context, a createAnswer, status int, named string) (createEnd, bool) {
	c := s.c
	if named != c.key.id {
		c.addNamedAnother(&s.diags, status, named, "")
		return s.failed()
	}
	why := fmt.Sprintf("answered %d naming it as created", status)
	if !c.canProve() {
		c.addUnprovable(&s.diags, why)
		return s.failed()
	}
	made := createdAs{id: named, claimed: c.key.durableToken}
	if l := c.lookup(ctx, named); l.found {
		if c.proof(named, l) == "" {
			c.addNotOurs(&s.diags, named, l, why, a)
			return s.failed()
		}
		made.uid = l.uid
	}
	s.diags.AddWarning(
		"The "+c.kind+slowCreateWarning,
		fmt.Sprintf("The platform answered %d and named %s %q as created, so this apply "+
			"waits for it to settle rather than sending the create again.", status, c.kind, named),
	)
	return createEnd{outcome: createDone, made: made}, true
}

const slowCreateWarning = " was created, and its workflow was slow to start"

func (c convergingCreate) pause(ctx context.Context, n int) error {
	sleep := c.sleep
	if sleep == nil {
		sleep = sleepOrCancel
	}
	return sleep(ctx, fullJitter(backoffCeiling(c.retryWait, n, time.Minute)))
}

func (c convergingCreate) lostRace(a createAnswer) bool {
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(a.resp, a.body), &refusal) && slices.ContainsFunc(c.retryOn, refusal.HasReason)
}
