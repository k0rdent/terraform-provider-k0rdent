package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (c convergingCreate) run(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	outcome, made, diags := c.converge(ctx)
	if outcome == createUnconfirmed {
		// State keeps the ID with no UID, so no diagnostic may print it.
		diags = hideUnprovenID(diags, made.id)
	}
	return outcome, made, diags
}

func (c convergingCreate) converge(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	ctx = k0rdent.WithRequestOperation(withPermit(ctx, createPermit(c)), c.operation)
	ctx = awaitsCreateAnswer(ctx, c.operation)
	s := &createSubmission{c: c}
	if c.useSDK && c.key.durableToken {
		return s.runWithSDK(ctx)
	}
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
		return s.refused()
	case !l.found:
		return createEnd{}, false
	case c.proof(id, l) == "":
		c.addNotOurs(&s.diags, id, l, "was stopped before sending it", createAnswer{})
		return s.refused()
	case refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid):
		return s.refused()
	case c.waitDeleting != nil && l.state == stateDeleting:
		if err := c.waitDeleting(ctx, id); err != nil {
			addWaitError(&s.diags, fmt.Sprintf("The %s did not finish deleting before create", c.kind), err)
			return s.refused()
		}
		return createEnd{}, false
	default:
		return createEnd{outcome: createDone, made: createdAs{id: id, uid: l.uid, claimed: true}}, true
	}
}

func (k stateKind[B]) newCreate(operation string, key createKey, importID func(string) string) convergingCreate {
	return convergingCreate{
		operation: operation, key: key, importID: importID,
		lookupBeforeSend: key.durableToken,
		kind:             k.name, resourceName: ResourceName(k.resource), what: apiCall("create the " + k.name),
	}
}

func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run "+
		"`terraform apply -replace=<address>` with this resource's address, such as %s.example, then "+
		"remove `allow_replace`. To delete it, run `terraform destroy`.", kind, resourceName)
}

func addTeardownError(diags *diag.Diagnostics, kind, state string) {
	diags.AddError("The unfinished "+kind+" create is being torn down", fmt.Sprintf("The platform reports %q. Don't send another delete. Plan again after the object answers 404.", state))
}

// The first create has no predecessor. A resend requires a fresh, definitive
// absence. A found object must instead go through recovery.
func createPermit(c convergingCreate) writePermit {
	sent := false
	return func(ctx context.Context) error {
		if !sent {
			sent = true
			return nil
		}
		if c.lookup == nil {
			return errMissingProof
		}
		answer := c.lookup(ctx, c.key.id)
		if answer.failed() || answer.found {
			return errors.New("cannot resend create without confirming absence. Check ownership and plan again")
		}
		return nil
	}
}
