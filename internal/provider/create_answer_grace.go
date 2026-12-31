package provider

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"time"
)

// createAnswerGrace is how long an interrupted create waits for the answer to
// the request it already sent. GitHub Actions sends SIGTERM 7.5 seconds after
// a cancel's SIGINT, and Terraform takes that as a second interrupt and exits.
// Five seconds leaves the rest for Terraform to write state.
const createAnswerGrace = 5 * time.Second

type createAnswerKey struct{}

// awaitsCreateAnswer marks ctx's create so an interrupt doesn't drop an answer
// already on its way. That answer can carry the object's UID, which nothing
// read later can prove for an ID set in configuration.
func awaitsCreateAnswer(ctx context.Context, operation string) context.Context {
	return context.WithValue(ctx, createAnswerKey{}, operation)
}

// outliveInterrupt returns a context that keeps ctx's deadline and ends grace
// after ctx is interrupted, or at once if send wasn't called yet. The sender
// calls send before the first byte that lets the platform act. It reports false
// if the interrupt came first, and nothing may be sent then.
func outliveInterrupt(ctx context.Context, grace time.Duration) (sendCtx context.Context, send func() bool, done func()) {
	const sending, stopped = 1, 2
	var first atomic.Int32
	detached := context.WithoutCancel(ctx)
	sendCtx, cancel := context.WithCancel(detached)
	if deadline, ok := ctx.Deadline(); ok {
		cancel() // Replaced by one with the deadline.
		sendCtx, cancel = context.WithDeadline(detached, deadline)
	}
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return // sendCtx has the same deadline.
		}
		if !first.CompareAndSwap(0, stopped) {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-sendCtx.Done():
			}
		}
		cancel()
	})
	send = func() bool { return first.CompareAndSwap(0, sending) || first.Load() == sending }
	return sendCtx, send, func() {
		stop()
		cancel()
	}
}

// sendingBody is the body of a create. Without all of it the platform makes
// nothing, so its first read decides between the send and an interrupt.
type sendingBody struct {
	io.ReadCloser
	send func() bool
}

func (b sendingBody) Read(p []byte) (int, error) {
	if !b.send() {
		return 0, context.Canceled
	}
	return b.ReadCloser.Read(p)
}

// cancelOnClose ends a request's context once its answer has been read.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *cancelOnClose) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}
