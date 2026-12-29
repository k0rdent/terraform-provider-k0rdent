package provider

import (
	"context"
	"errors"
	"time"
)

// interruptedReadLimit caps how long a follow-up read can continue after the
// run is cancelled. A pipeline runner may kill the process before
// Terraform saves state.
const interruptedReadLimit = 2 * time.Second

// outliveOperation gives a follow-up read its own time limit because the
// operation may have exhausted ctx's deadline. The read can then record the
// platform result. Cancellation caps the remaining time at
// interruptedReadLimit, measured from cancellation or from the start of the
// read if the run was already cancelled.
func outliveOperation(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), limit)
	run := runOf(ctx)
	stop := context.AfterFunc(run, func() {
		if interruptedRun(run) {
			time.AfterFunc(interruptedReadLimit, cancel)
		}
	})
	return readCtx, func() {
		stop()
		cancel()
	}
}

func interruptedRun(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded)
}

type runKey struct{}

// withRun remembers ctx as the run's own context, from before an operation's
// timeout. After that timeout, only the run's context still shows a cancel.
func withRun(ctx context.Context) context.Context {
	if ctx.Value(runKey{}) != nil {
		return ctx
	}
	return context.WithValue(ctx, runKey{}, ctx)
}

func runOf(ctx context.Context) context.Context {
	if run, ok := ctx.Value(runKey{}).(context.Context); ok {
		return run
	}
	return ctx
}
