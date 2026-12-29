package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// withHandoff makes the writes under ctx take turns with the other addresses
// of this CLI run that can own the same object. A rename's delete and its claim
// run at once, and a claim written between the delete's last read and its
// request would lose the object it had just claimed.
func withHandoff(ctx context.Context, meta *Meta, scope derivedIDScope, id string) context.Context {
	return context.WithValue(ctx, handoffKey{}, handoff(func(ctx context.Context) (func(), error) {
		return lockHandoff(ctx, meta, explicitID{scope, id})
	}))
}

// errHandoffWait ends a write that never got its turn, so it wasn't sent.
var errHandoffWait = errors.New("another address was still writing to the object, so this request wasn't sent")

// lockHandoff takes turns within this provider first, then with the other
// providers of the run. Without a shared store only this provider's own
// addresses take turns, which leaves out renames to another provider alias.
func lockHandoff(ctx context.Context, meta *Meta, object explicitID) (release func(), err error) {
	reservation := openCreatingReservation(meta, object.slot())
	if reservation.ids == nil {
		return func() { /* Nothing is held. */ }, nil
	}
	local, err := reservation.ids.lockLocal(ctx, reservation.slot)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errHandoffWait, err)
	}
	if reservation.unshared != nil {
		warnHandoff(ctx, "could not lock the object against other provider aliases", reservation.unshared)
	}
	if reservation.run == nil {
		return local, nil
	}
	unlock, err := reservation.run.LockHandoff(ctx, reservation.slot.endpoint, reservation.slot.id)
	switch {
	case err != nil && ctx.Err() != nil:
		local()
		return nil, fmt.Errorf("%w: %w", errHandoffWait, err)
	case err != nil:
		warnHandoff(ctx, "could not lock the object against other provider aliases", err)
		return local, nil
	}
	return func() {
		if err := unlock(); err != nil {
			warnHandoff(ctx, "could not unlock the object", err)
		}
		local()
	}, nil
}

func (ids *derivedCreateIDs) lockLocal(ctx context.Context, slot derivedCreateSlot) (release func(), err error) {
	entry, _ := ids.handoffs.LoadOrStore(slot, make(chan struct{}, 1))
	turn, ok := entry.(chan struct{})
	if !ok {
		return nil, errors.New("invalid object lock")
	}
	select {
	case turn <- struct{}{}:
		return func() { <-turn }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func warnHandoff(ctx context.Context, what string, err error) {
	tflog.Warn(ctx, what, map[string]any{nameError: redactDiagnosticText(err.Error())})
}
