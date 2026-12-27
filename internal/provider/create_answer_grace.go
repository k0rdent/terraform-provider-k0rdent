package provider

import (
	"context"
	"errors"
	"io"
	"net/http/httptrace"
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
// after ctx is interrupted, or at once if the request wasn't sent yet.
func outliveInterrupt(ctx context.Context, grace time.Duration) (context.Context, func()) {
	var sent atomic.Bool
	detached := httptrace.WithClientTrace(context.WithoutCancel(ctx),
		&httptrace.ClientTrace{WroteHeaders: func() { sent.Store(true) }})
	sendCtx, cancel := context.WithCancel(detached)
	if deadline, ok := ctx.Deadline(); ok {
		cancel() // Replaced by one with the deadline.
		sendCtx, cancel = context.WithDeadline(detached, deadline)
	}
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return // sendCtx has the same deadline.
		}
		if sent.Load() {
			timer := time.NewTimer(grace)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-sendCtx.Done():
			}
		}
		cancel()
	})
	return sendCtx, func() {
		stop()
		cancel()
	}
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
