package provider

import (
	"context"
	"errors"
	"time"
)

// interruptedReadLimit is what a read that outlives its operation gets once the
// run is cancelled. A pipeline kills a run that doesn't stop soon, and then
// Terraform saves no state. GitHub Actions gives 10 seconds in all.
const interruptedReadLimit = 2 * time.Second

// outliveOperation returns a context for a read that follows a stopped
// operation, such as one that records what the platform did. The operation may
// have spent ctx's deadline, so the read gets limit of its own. A cancelled run
// cuts that to interruptedReadLimit from the cancel, or from now if it came
// earlier.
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
