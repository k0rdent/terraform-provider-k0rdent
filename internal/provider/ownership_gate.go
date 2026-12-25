package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// A permit belongs to one operation. The transport uses the same check as
// the SDK call, after backoff, immediately before resending.
type permitKey struct{}
type writePermit func(context.Context) error

func withPermit(ctx context.Context, check writePermit) context.Context {
	return context.WithValue(ctx, permitKey{}, check)
}
func ownershipGate(ctx context.Context) error {
	check, ok := ctx.Value(permitKey{}).(writePermit)
	if !ok || check == nil {
		return errMissingProof
	}
	return check(ctx)
}

var errMissingProof = errors.New("state cannot prove ownership. Verify the object and explicitly import it before retrying")

func errMissingHeldUID(importID, idAttribute string) error {
	return errors.New("state contains no UID. " + reimportSteps(importID, idAttribute))
}

func reimportSteps(importID, idAttribute string) string {
	return fmt.Sprintf("First, note the `%s` and any scope fields needed for the import ID:\n\n"+
		"    terraform state show <address>\n\n"+
		"Verify that the live object is the one this configuration describes before removing the state entry. "+
		"Replace the placeholders in the import ID with the values you noted.\n\n"+
		"    terraform state rm <address>\n"+
		"    terraform import <address> %s\n\n"+
		"Make a new plan before retrying. To delete it instead, import it first and then run `terraform destroy`.",
		idAttribute, importID)
}

// A handoff holds the object for one write, from its ownership read to its
// answer, so no other address of this CLI run can write to it in between.
type handoffKey struct{}
type handoff func(context.Context) (release func(), err error)

func takeHandoff(ctx context.Context) (release func(), err error) {
	if take, ok := ctx.Value(handoffKey{}).(handoff); ok {
		return take(ctx)
	}
	return func() { /* Nothing is held. */ }, nil
}

func managedWrite[T any](ctx context.Context, send func(context.Context) (T, error)) (T, error) {
	release, err := takeHandoff(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	defer release()
	if err := ownershipGate(ctx); err != nil {
		var zero T
		return zero, err
	}
	return send(ctx)
}
func managedExchange[T any](ctx context.Context, send func(context.Context) (T, behavior.Response, error)) (T, behavior.Response, error) {
	if err := ownershipGate(ctx); err != nil {
		var zero T
		return zero, behavior.Response{}, err
	}
	return send(ctx)
}

// An initial POST may establish identity or follow an explicit preflight.
// Repeating it always requires new evidence.
func afterInitial(initial bool, verify writePermit) writePermit {
	return func(ctx context.Context) error {
		if initial {
			initial = false
			return nil
		}
		return verify(ctx)
	}
}
