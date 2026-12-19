package provider

import (
	"context"
	"errors"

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

func managedWrite[T any](ctx context.Context, send func(context.Context) (T, error)) (T, error) {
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
