package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func (c convergingCreate) run(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	ctx = k0rdent.WithRequestOperation(withPermit(ctx, createPermit(c)), c.operation)
	ctx = awaitsCreateAnswer(ctx, c.operation)
	outcome, made, diags := c.converge(ctx)
	c.freed.report(&diags, c.kind, outcome == createDone)
	return outcome, made, diags
}

func (c convergingCreate) converge(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	s := &createSubmission{c: c}
	end := s.submit(ctx)
	if end.made.uid == "" && s.open != nil && ctx.Err() != nil {
		end = s.lookAfterStop(ctx, end)
	}
	return end.outcome, end.made, s.diags
}

func (s *createSubmission) submit(ctx context.Context) createEnd {
	c := s.c
	if c.lookupBeforeSend {
		if end, ok := s.recoverExisting(ctx); ok {
			return end
		}
	}
	attempt := func(ctx context.Context) (createEnd, bool) { return s.answer(ctx, s.send(ctx)) }
	if c.useSDK && c.key.durableToken {
		attempt = s.sdkAttempt
	}
	for {
		if end, ok := attempt(ctx); ok {
			return end
		}
	}
}

func (k stateKind[B]) newCreate(operation string, key createKey, importID func(string) string) convergingCreate {
	return convergingCreate{
		operation: operation, key: key, importID: importID,
		lookupBeforeSend: true,
		kind:             k.name, resourceName: ResourceName(k.resource), what: apiCall("create the " + k.name),
	}
}

func replaceAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To create the %s again, set `allow_replace = true` on this resource, run %s To delete it, run `terraform destroy`.",
		kind, shellCommands("terraform apply -replace='<address>'", " with this resource's address, such as "+resourceName+
			".example, then remove `allow_replace`."))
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
			return errResendUnchecked
		}
		return nil
	}
}
