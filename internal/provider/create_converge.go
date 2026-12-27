package provider

import (
	"context"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

func (s *createSubmission) lostAnswer(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	if ctx.Err() != nil {
		c.addUnconfirmed(&s.diags, a.err, nil)
		return ended(c.unconfirmed(s.diags))
	}
	l := c.lookup(ctx, c.key.id)
	if l.failed() {
		c.addUnconfirmed(&s.diags, a.err, &l)
		return ended(c.unconfirmed(s.diags))
	}
	if l.found {
		return ended(c.claim(&s.diags, c.key.id, l, "lost its answer", a))
	}
	s.lost++
	if s.lost >= createAttempts {
		addAPIError(&s.diags, c.what, nil, nil, a.err)
		return s.failed()
	}
	tflog.Info(ctx, "the create's answer was lost and the id reads as absent, so sending it again",
		map[string]any{"id": c.key.id, nameAttempt: s.lost + 1, nameError: redactDiagnosticText(a.err.Error())})
	return createEnd{}, false
}

func (s *createSubmission) conflict(ctx context.Context, a createAnswer) (createEnd, bool) {
	c := s.c
	l := c.lookup(ctx, c.key.id)
	switch {
	case l.failed():
		addAPIError(&s.diags, c.what, a.resp, a.body, nil)
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return s.failed()
	case l.found && c.proof(c.key.id, l) != "":
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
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
		return ended(c.claim(&s.diags, c.key.id, l, "answered 409", a))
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
		return s.namedTimeout(ctx, status, named)
	}
	l := c.lookup(ctx, c.key.id)
	if l.found {
		return ended(c.claim(&s.diags, c.key.id, l, fmt.Sprintf("answered %d", status), a))
	}
	addAPIError(&s.diags, c.what, a.resp, a.body, nil)
	if l.failed() {
		addLookupError(&s.diags, c.kind, c.key.id, l)
		return ended(c.unconfirmed(s.diags))
	}
	return s.failed()
}

func (s *createSubmission) namedTimeout(ctx context.Context, status int, named string) (createEnd, bool) {
	c := s.c
	if named != c.key.id {
		c.addNamedAnother(&s.diags, status, named)
		return s.failed()
	}
	s.diags.AddWarning(
		fmt.Sprintf("The %s was created, and its workflow was slow to start", c.kind),
		fmt.Sprintf("The platform answered %d and named %s %q as created, so this apply "+
			"waits for it to settle rather than sending the create again.", status, c.kind, named),
	)
	made := createdAs{id: named}
	if l := c.lookup(ctx, named); l.found {
		made.uid = l.uid
	}
	return createEnd{outcome: createDone, made: made}, true
}

func (c convergingCreate) claim(diags *diag.Diagnostics, id string, l createLookup, why string, a createAnswer) (createOutcome, createdAs, diag.Diagnostics) {
	proof := c.proof(id, l)
	if proof == "" {
		c.addNotOurs(diags, id, l, why, a)
		return createFailed, createdAs{}, *diags
	}
	if c.key.durableToken && refuseAdoptionWithoutUID(diags, c.kind, l.uid) {
		return createFailed, createdAs{}, *diags
	}
	c.claims.remember(l.uid)
	carries := ", so this apply carries on with it rather than creating another."
	diags.AddWarning(
		fmt.Sprintf("The %s was created, though the create did not say so", c.kind),
		fmt.Sprintf("The create for %s %q %s. Reading it back found it, and %s%s", c.kind, id, why, proof, carries),
	)
	return createDone, createdAs{id: id, uid: l.uid, adopted: c.key.durableToken}, *diags
}

func (c convergingCreate) addUnconfirmed(diags *diag.Diagnostics, sendErr error, l *createLookup) {
	detail := fmt.Sprintf("The create for %s %q got no answer: %s", c.kind, c.key.id, sendErr)
	if l != nil {
		detail += fmt.Sprintf("\n\nReading %q back to see whether it landed failed too: %s",
			c.key.id, lookupErrorText(*l))
	}
	if c.key.durableToken {
		detail += "\n\nNothing is recorded. Plan again with the same `id`, `region`, `project`, and `create_token` so the next apply can recover the " + c.kind + " if the create landed."
	} else if c.key.generated {
		detail += fmt.Sprintf("\n\nState records %q so that the next run reads it back rather than "+
			"creating another. Terraform marks it tainted: if the next plan finds it and proposes to "+
			"replace it, `terraform untaint` keeps it as it is.", c.key.id)
	} else {
		detail += fmt.Sprintf("\n\nNothing is recorded in state, because %q was set in configuration "+
			"and may name a %s this state does not manage. If the create did land, the next run's "+
			"create answers 409 and gives the import command.", c.key.id, c.kind)
		if c.tokenSetting {
			detail += " " + interruptedCreateAdvice
		}
	}
	diags.AddError(fmt.Sprintf("Could not confirm the %s was created", c.kind), redactDiagnosticText(detail))
}

func (f createFinish[M]) run(ctx context.Context, create convergingCreate, plan tfsdk.Plan, state *tfsdk.State, private privateWriter, diags *diag.Diagnostics) (M, bool) {
	var none M
	outcome, made, createDiags := create.run(ctx)
	diags.Append(createDiags...)
	if outcome == createFailed {
		return none, false
	}
	id := made.id
	diags.Append(recordUnconfirmed(ctx, plan, state, id)...)
	if f.parentAttr != "" {
		diags.Append(state.SetAttribute(ctx, path.Root(f.parentAttr), f.parentID)...)
	}
	setCreatedScope(ctx, f.target, state, diags)
	diags.Append(recordUID(ctx, private, made.uid)...)
	if outcome == createUnconfirmed {
		return none, false
	}

	got, ok := finishCreateWait(f.wait(ctx, id), create.kind, create.resourceName, func(err error) {
		summary := f.waitSummary
		if summary == "" {
			summary = fmt.Sprintf("The %s did not become active", create.kind)
		}
		switch {
		case f.reportWait != nil:
			f.reportWait(diags, summary, err)
		case failedWhenStopped(err):
			addAdvisedError(diags, summary, "Nothing was deleted. "+
				replaceAdvice(create.kind, create.resourceName), err)
		default:
			addWaitError(diags, summary, err)
		}
	}, createWaitReadback[M]{
		read:        func() (M, bool, diag.Diagnostics) { return f.read(ctx, id) },
		goneSummary: fmt.Sprintf("The new %s could not be read back", create.kind),
		goneDetail:  fmt.Sprintf("`%s` reported %q as created but reading it answered 404.", f.operation, id),
	}, diags)
	if !ok {
		return got, false
	}
	uid := got.scoped().uid
	if made.uid != "" && uid != "" && made.uid != uid {
		diags.AddError(fmt.Sprintf("The new %s changed identity during create", create.kind),
			fmt.Sprintf("Reading %q found another object under that ID. Terraform kept the created object's UID in state. Run `terraform plan` to refresh state before applying again.", id))
		return none, false
	}
	diags.Append(state.Set(ctx, &got)...)
	if made.adopted && refuseAdoptedDrift(create, plan, state, diags) {
		return none, false
	}
	diags.Append(recordUID(ctx, private, uid)...)
	return got, true
}

func (c convergingCreate) run(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	s := &createSubmission{c: c}
	if c.lookupBeforeSend {
		if end, ok := s.recoverExisting(ctx); ok {
			return end.outcome, end.made, s.diags
		}
	}
	for {
		if end, ok := s.answer(ctx, c.send(ctx)); ok {
			return end.outcome, end.made, s.diags
		}
	}
}

func (s *createSubmission) recoverExisting(ctx context.Context) (createEnd, bool) {
	c := s.c
	id := c.key.id
	l := c.lookup(ctx, id)
	switch {
	case l.failed():
		s.diags.AddError(fmt.Sprintf("Could not check whether the %s already exists", c.kind),
			redactDiagnosticText(fmt.Sprintf("Reading %q before create failed. Nothing was sent. %s", id, lookupErrorText(l))))
		return s.failed()
	case !l.found:
		return createEnd{}, false
	case c.proof(id, l) == "":
		c.addNotOurs(&s.diags, id, l, "was stopped before sending it", createAnswer{})
		return s.failed()
	case refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid):
		return s.failed()
	default:
		c.claims.remember(l.uid)
		return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, adopted: true}}, true
	}
}

type createSubmission struct {
	c           convergingCreate
	diags       diag.Diagnostics
	lost, raced int
}

type createEnd struct {
	outcome createOutcome
	made    createdAs
}

func ended(outcome createOutcome, made createdAs, _ diag.Diagnostics) (createEnd, bool) {
	return createEnd{outcome: outcome, made: made}, true
}

func (s *createSubmission) answer(ctx context.Context, a createAnswer) (createEnd, bool) {
	switch status := statusOf(a.resp); {
	case a.rejected != nil:
		addWaitError(&s.diags, fmt.Sprintf("Could not %s", s.c.what), a.rejected)
		return s.failed()
	case a.err == nil && status/100 == 2:
		return s.accepted(a)
	case a.err != nil:
		return s.lostAnswer(ctx, a)
	case status == http.StatusConflict:
		return s.conflict(ctx, a)
	case status == http.StatusBadGateway || status == http.StatusGatewayTimeout:
		return s.gateway(ctx, a, status)
	default:
		if s.c.refused == nil || !s.c.refused(&s.diags, a.resp, a.body) {
			addAPIError(&s.diags, s.c.what, a.resp, a.body, nil)
		}
		return s.failed()
	}
}

func (s *createSubmission) failed() (createEnd, bool) {
	return createEnd{outcome: createFailed}, true
}

func (s *createSubmission) accepted(a createAnswer) (createEnd, bool) {
	c := s.c
	if a.id != "" && a.id != c.key.id {
		c.addNamedAnother(&s.diags, statusOf(a.resp), a.id)
		return s.failed()
	}
	return createEnd{outcome: createDone, made: createdAs{id: c.key.id, uid: a.uid}}, true
}
