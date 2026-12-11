package behavior

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// WaitOptions configures Wait. Interval must be positive and bounds how often the
// read runs, Success and Failure list the states that end a wait, and Deleting
// expects the resource to disappear.
type WaitOptions struct {
	Interval time.Duration
	Success  []string
	Failure  []string
	Deleting bool
}

// Wait polls until the resource reaches a configured end state. The return
// value is the last observed resource, including on failure or cancellation.
// A read can report an observed state together with a lifecycle error.
func Wait[T any](ctx context.Context, id string, opts WaitOptions, read func(context.Context) (T, string, error)) (T, error) {
	var last T
	var lastState string
	var lastErr error
	if opts.Interval <= 0 {
		return last, errors.New("poll interval must be positive")
	}

	for {
		if cause := ctx.Err(); cause != nil {
			return last, fmt.Errorf("waiting for %q (last state %q): %w", id, lastState, errors.Join(cause, lastErr))
		}
		value, state, err := read(ctx)
		lastErr = err
		if err == nil || state != "" {
			last, lastState = value, state
		}
		if ctx.Err() != nil {
			continue
		}
		if done, outcomeErr := waitOutcome(id, opts, lastState, err); done {
			return last, outcomeErr
		}
		if err := pause(ctx, opts.Interval); err != nil {
			return last, fmt.Errorf("waiting for %q (last state %q): %w", id, lastState, errors.Join(err, lastErr))
		}
	}
}

func waitOutcome(id string, opts WaitOptions, state string, err error) (bool, error) {
	switch {
	case err == nil && slices.Contains(opts.Failure, state):
		return true, fmt.Errorf("waiting for %q: resource entered %q", id, state)
	case err == nil:
		return !opts.Deleting && slices.Contains(opts.Success, state), nil
	case errors.Is(err, k0rdent.ErrNotFound):
		return opts.Deleting, nil
	case errors.Is(err, k0rdent.ErrAttemptTimeout) && !errors.Is(err, k0rdent.ErrTokenMint):
		return false, nil
	default:
		return true, fmt.Errorf("waiting for %q (last state %q): %w", id, state, err)
	}
}

func pause(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
