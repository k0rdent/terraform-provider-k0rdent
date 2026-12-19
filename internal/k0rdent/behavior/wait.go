package behavior

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"syscall"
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
	// WaitForVisibility allows service 404s until the resource is first observed.
	WaitForVisibility bool
}

// Wait polls until the resource reaches a configured end state. The return
// value is the last observed resource, including on failure or cancellation.
// A read can report an observed state together with a lifecycle error.
// Transient read failures are retried. If the wait expires, it reports the
// latest read failure since the last successful read, if any.
func Wait[T any](ctx context.Context, id string, opts WaitOptions, read func(context.Context) (T, string, error)) (T, error) {
	var last T
	var lastState string
	var lastErr error
	if opts.Interval <= 0 {
		return last, errors.New("poll interval must be positive")
	}

	for ctx.Err() == nil {
		value, state, err := read(ctx)
		retryDelay := transientReadDelay(err, opts.Interval)
		switch {
		case err == nil:
			lastErr = nil
		case retryDelay > 0, opts.WaitForVisibility && errors.Is(err, k0rdent.ErrNotFound), !errors.Is(err, ctx.Err()):
			lastErr = err
		}
		if err == nil || state != "" {
			last, lastState = value, state
			opts.WaitForVisibility = false
		}
		if ctx.Err() != nil {
			break
		}
		if done, outcomeErr := waitOutcome(id, opts, lastState, err, retryDelay > 0); done {
			return last, outcomeErr
		}
		if pause(ctx, max(opts.Interval, retryDelay)) != nil {
			break
		}
	}
	return last, fmt.Errorf("waiting for %q (last state %q): %w", id, lastState, errors.Join(ctx.Err(), lastErr))
}

func waitOutcome(id string, opts WaitOptions, state string, err error, transient bool) (bool, error) {
	switch {
	case err == nil && slices.Contains(opts.Failure, state):
		return true, fmt.Errorf("waiting for %q: resource entered %q", id, state)
	case err == nil:
		return !opts.Deleting && slices.Contains(opts.Success, state), nil
	case errors.Is(err, k0rdent.ErrNotFound):
		if opts.Deleting || opts.WaitForVisibility {
			return opts.Deleting, nil
		}
	case transient:
		return false, nil
	}
	return true, fmt.Errorf("waiting for %q (last state %q): %w", id, state, err)
}

// Windows socket calls return Winsock codes. Go's syscall.ECONN* constants
// on Windows do not match those codes.
const (
	wsaConnAborted syscall.Errno = 10053
	wsaConnReset   syscall.Errno = 10054
	wsaConnRefused syscall.Errno = 10061
)

func transientReadDelay(err error, interval time.Duration) time.Duration {
	if err == nil || errors.Is(err, k0rdent.ErrTokenMint) {
		return 0
	}
	apiErr, hasResponse := errors.AsType[*k0rdent.APIError](err)
	if hasResponse && (apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusServiceUnavailable) {
		after, _ := ParseRetryAfter(apiErr.Header.Get("Retry-After"), time.Now())
		return max(interval, after)
	}
	if errors.Is(err, k0rdent.ErrAttemptTimeout) {
		return interval
	}
	if hasResponse && apiErr.StatusCode >= 300 {
		if isTransientStatus(apiErr.StatusCode) {
			return interval
		}
		return 0
	}
	if transientReadTransport(err) {
		return interval
	}
	return 0
}

func transientReadTransport(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, wsaConnRefused) || errors.Is(err, wsaConnReset) || errors.Is(err, wsaConnAborted) {
		return true
	}
	if networkErr, ok := errors.AsType[net.Error](err); ok && networkErr.Timeout() && !errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	return false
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
