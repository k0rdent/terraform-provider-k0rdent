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

// errMissingHeldUID reports that the row lacks a UID. A refresh can recover
// some rows left by v0.1.0. See legacyRows.
func errMissingHeldUID(importID, idAttribute string) error {
	return errors.New("state contains no UID, so nothing proves which object it belongs to. " +
		"A refresh records the UID for a row that provider v0.1.0 left this way, unless the live object contradicts the row. " +
		"If the live object is yours, import it again.\n\n" + reimportSteps(importID, idAttribute))
}

func reimportSteps(importID, idAttribute string) string {
	return fmt.Sprintf("First, note the `%s` and any scope fields needed for the import ID:\n\n"+
		"%s\n\n"+
		"Verify that the live object is the one this configuration describes before removing the state entry. "+
		"Replace the placeholders in the import ID with the values you noted.\n\n"+
		"%s\n\n"+
		"Make a new plan before retrying. To delete it instead, import it first and then run `terraform destroy`.",
		idAttribute, shellCommands("    terraform state show '<address>'"),
		shellCommands("    terraform state rm '<address>'\n    terraform import '<address>' "+importID))
}

func managedWrite[T any](ctx context.Context, send func(context.Context) (T, error)) (T, error) {
	if err := ownershipGate(ctx); err != nil {
		var zero T
		return zero, err
	}
	return send(ctx)
}

type firstDeleteKey struct{}

// checkedDelete is managedWrite for a DELETE. The transport runs the check
// after the wait for a token, right before it sends, so an object replaced
// during that wait is left alone. A check that stops the DELETE is returned as
// it is, because nothing was sent.
func checkedDelete[T any](ctx context.Context, send func(context.Context) (T, error)) (T, error) {
	var stopped error
	check := func(context.Context) error {
		// The caller's context keeps the check's reads out of the DELETE's budget.
		stopped = ownershipGate(ctx)
		return stopped
	}
	got, err := send(context.WithValue(ctx, firstDeleteKey{}, writePermit(check)))
	if stopped != nil {
		var zero T
		return zero, stopped
	}
	return got, err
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
