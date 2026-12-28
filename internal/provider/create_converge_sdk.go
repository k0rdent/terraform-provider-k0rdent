package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	sdk "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/sdk/recovery"
)

func (s *createSubmission) runWithSDK(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
	for {
		if end, ok := s.sdkAttempt(ctx); ok {
			return end.outcome, end.made, s.diags
		}
	}
}

func (s *createSubmission) sdkAttempt(ctx context.Context) (createEnd, bool) {
	c := s.c
	key := c.key.sdkKey()
	var sent *createAnswer
	var last createLookup
	receipt, err := sdk.CreateOrAdopt(ctx, key, false,
		func(ctx context.Context) (createdAs, sdk.CreateIdentity, int, error) {
			a := c.send(ctx)
			sent = &a
			return createdAs{id: a.id, uid: a.uid}, sdk.CreateIdentity{ID: a.id, UID: a.uid}, statusOf(a.resp), a.err
		},
		func(ctx context.Context, _ string) (sdk.CreateLookup[createdAs], error) {
			return c.sdkLookup(ctx, key, &last)
		})
	if err != nil {
		return s.sdkRefusal(ctx, sent, last, err)
	}
	if !receipt.Adopted {
		return s.accepted(ctx, *sent)
	}
	if refuseAdoptionWithoutUID(&s.diags, c.kind, receipt.Identity.UID) {
		return s.failed()
	}
	proof := c.proof(key.ID, last)
	s.diags.AddWarning(fmt.Sprintf("The %s matches the original create token", c.kind),
		redactDiagnosticText(fmt.Sprintf("Reading %s %q confirmed %s. This apply continues with that object.", aKindMidSentence(c.kind), key.ID, proof)))
	return createEnd{outcome: createDone, made: createdAs{id: key.ID, uid: receipt.Identity.UID, claimed: true}}, true
}

// sdkLookup keeps the last read in l, which the refusal then explains.
func (c convergingCreate) sdkLookup(ctx context.Context, key sdk.CreateKey, l *createLookup) (sdk.CreateLookup[createdAs], error) {
	var none sdk.CreateLookup[createdAs]
	*l = c.lookup(ctx, key.ID)
	if l.found && goingAway(l.state) && c.waitDeleting != nil && key.Owns(sdk.CreateIdentity{ID: key.ID, UID: l.uid, Token: l.token}) {
		if err := c.waitDeleting(ctx, key.ID); err != nil {
			return none, err
		}
		*l = c.lookup(ctx, key.ID)
	}
	if l.failed() {
		return none, errors.New(lookupErrorText(*l))
	}
	identity := sdk.CreateIdentity{ID: key.ID, UID: l.uid, Token: l.token}
	return sdk.CreateLookup[createdAs]{Object: createdAs{id: key.ID, uid: l.uid}, Identity: identity, Found: l.found}, nil
}

func (s *createSubmission) sdkRefusal(ctx context.Context, sent *createAnswer, l createLookup, err error) (createEnd, bool) {
	c := s.c
	var ownership *sdk.OwnershipError
	if errors.As(err, &ownership) {
		if c.proof(c.key.id, l) != "" && refuseAdoptionWithoutUID(&s.diags, c.kind, l.uid) {
			return s.failed()
		}
		if sent == nil {
			c.addNotOurs(&s.diags, c.key.id, l, "was stopped before sending it", createAnswer{})
		} else {
			c.addNotOurs(&s.diags, c.key.id, l, createConflictWhy, *sent)
		}
		return s.failed()
	}
	if sent != nil {
		if sent.conflicted() && l.absent() {
			return s.conflict(ctx, *sent, l)
		}
		// Status-specific waits and lost responses still use the existing retry rules.
		return s.answer(ctx, *sent)
	}
	if l.failed() {
		c.addUnread(&s.diags, c.key.id, l)
		return s.failed()
	}
	s.diags.AddError(fmt.Sprintf("Could not check whether the %s already exists", c.kind),
		redactDiagnosticText(fmt.Sprintf("Reading %q before create failed. Nothing was sent. %s", c.key.id, err)))
	return s.failed()
}
