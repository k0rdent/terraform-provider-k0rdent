package behavior

import (
	"context"
	"sync/atomic"
)

type finalAnswersKey struct{}

// WithFinalAnswers marks a final readback. A complete, non-retryable HTTP
// refusal remains authoritative if the context ends during the read.
func WithFinalAnswers(ctx context.Context) context.Context {
	return context.WithValue(ctx, finalAnswersKey{}, new(atomic.Bool))
}

// FinalRefusalReceived reports whether the marked read received a complete,
// non-retryable HTTP refusal.
func FinalRefusalReceived(ctx context.Context) bool {
	answered, ok := ctx.Value(finalAnswersKey{}).(*atomic.Bool)
	return ok && answered.Load()
}

// recordFinalRefusal records a complete refusal if ctx marks a final readback.
func recordFinalRefusal(ctx context.Context) bool {
	answered, ok := ctx.Value(finalAnswersKey{}).(*atomic.Bool)
	if ok {
		answered.Store(true)
	}
	return ok
}

// WithoutFinalAnswers unmarks ctx for a read whose refusal the readback
// tolerates, so that refusal doesn't decide the readback.
func WithoutFinalAnswers(ctx context.Context) context.Context {
	return context.WithValue(ctx, finalAnswersKey{}, nil)
}
