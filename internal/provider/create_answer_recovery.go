package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const createAttempts = 3

func (s *createSubmission) recoverUnidentifiedReceipt(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	id := c.key.id
	l := createLookup{err: ctx.Err()}
	if l.err == nil {
		l = c.lookup(ctx, id)
	}
	why, missing := "answered without a resource UID", "resource UID in the create's answer"
	if a.uid != "" {
		why, missing = "answered without the resource ID", "resource ID in the create's answer"
	}
	if l.found && !l.failed() && l.uid != "" {
		// Apply the same ownership rule as for a lost create answer.
		a.err = answeredWithout(a.resp, missing)
		return ended(s.claim(l, why, a))
	}
	if !a.admitted && l.absent() {
		a.err = answeredWithout(a.resp, missing)
		return s.resendLostAnswer(ctx, a)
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
	default:
		detail += " The platform accepted the request but the lookup found no object. The provider did not send another create."
	}
	detail += " Nothing is recorded in state.\n\n"
	detail += fmt.Sprintf("Look for %s. %s", c.at(id), adoptAdvice(c.kind, l.uid, c.key.durableToken))
	s.diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
	return s.failed()
}

func (s *createSubmission) lostAnswer(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	if ctx.Err() != nil {
		c.addUnconfirmed(&s.diags, a.err, nil)
		return s.failed()
	}
	l := c.lookup(ctx, c.key.id)
	if l.failed() {
		c.addUnconfirmed(&s.diags, a.err, &l)
		return s.failed()
	}
	if l.found {
		return ended(s.claim(l, "lost its answer", a))
	}
	return s.resendLostAnswer(ctx, a)
}

func (s *createSubmission) resendLostAnswer(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	s.lost++
	if s.lost >= createAttempts {
		addAPIError(&s.diags, c.what, nil, nil, a.err)
		return s.failed()
	}
	tflog.Info(ctx, "the create's answer was lost and the id reads as absent, so sending it again",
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
	if c.conflictAdvice != nil {
		c.conflictAdvice(ctx, &s.diags)
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	return s.failed()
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
	l := c.lookup(ctx, c.key.id)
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
		fmt.Sprintf("The %s was created, and its workflow was slow to start", c.kind),
		fmt.Sprintf("The platform answered %d and named %s %q as created, so this apply "+
			"waits for it to settle rather than sending the create again.", status, c.kind, named),
	)
	return createEnd{outcome: createDone, made: made}, true
}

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
