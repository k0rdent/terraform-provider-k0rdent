package k0rdent

import (
	"context"
	"sync/atomic"
)

type deadlineStopKey struct{}

// WithDeadlineStop lets a transport report that it gave up on a request only
// because the context's deadline was too close for another attempt. The
// returned function reads that report. A caller that shares its request with
// others uses it to keep such a failure to itself.
func WithDeadlineStop(ctx context.Context) (context.Context, func() bool) {
	stopped := new(atomic.Bool)
	return context.WithValue(ctx, deadlineStopKey{}, stopped), stopped.Load
}

// ReportDeadlineStop makes the report WithDeadlineStop reads. It does nothing
// for a context without one.
func ReportDeadlineStop(ctx context.Context) {
	if stopped, ok := ctx.Value(deadlineStopKey{}).(*atomic.Bool); ok {
		stopped.Store(true)
	}
}
