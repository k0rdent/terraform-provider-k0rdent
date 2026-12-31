package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const mintTokenOperation = "mintToken"

// mintAttemptTimeout bounds one token request. Every operation waits on the same
// request, so one that never answers would otherwise hold them all until their deadlines.
const mintAttemptTimeout = 30 * time.Second

var (
	errMintTimeout    = errors.New("the token endpoint didn't answer within " + mintAttemptTimeout.String())
	errMintUnreadable = errors.New("the token endpoint's 200 answer wasn't complete JSON")
)

// mintInterrupted reports a token request that ended without a usable answer.
func mintInterrupted(err error) bool {
	var network net.Error
	return errors.Is(err, errMintTimeout) || errors.Is(err, errMintUnreadable) ||
		gatewayOrDrop(nil, err) || errors.As(err, &network) && network.Timeout()
}

func gatewayOrDrop(resp *http.Response, err error) bool {
	if err != nil {
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
	}
	return resp != nil && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
}

func droppedConnection(ctx context.Context, req *http.Request, err error) bool {
	if operation, _ := k0rdent.OperationIDFromContext(ctx); operation == mintTokenOperation {
		return ctx.Err() == nil && mintInterrupted(err)
	}
	return ctx.Err() == nil && idempotentMethod(req.Method) && gatewayOrDrop(nil, err)
}

func retryable(method, operation string, status int) (string, bool) {
	if operation == getClusterKubeconfigOperation {
		return "", false
	}
	switch status {
	case http.StatusTooManyRequests:
		return whyRateLimited, true
	case http.StatusServiceUnavailable:
		if repeatable(method, operation) || resendsUnavailableWrite(operation) {
			return whyUnavailable, true
		}
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		if repeatable(method, operation) {
			return whyGateway, true
		}
	}
	return "", false
}

// repeatable reports whether sending a request twice leaves the platform as sending it
// once does. A mint only issues a token, so a second one is safe although it's a POST.
func repeatable(method, operation string) bool {
	return idempotentMethod(method) || operation == mintTokenOperation
}

func idempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// These operations explicitly report that their 503 leaves the object unchanged.
func resendsUnavailableWrite(operation string) bool {
	switch operation {
	case operationCreateVPCPeering, "createFileStore", operationUpdateFileStore, "updateCluster":
		return true
	default:
		return false
	}
}

func (t rateLimitTransport) backoff(attempt int) time.Duration {
	return doubledUpTo(t.backoffBase, attempt, t.backoffCap)
}

func doubledUpTo(d time.Duration, n int, most time.Duration) time.Duration {
	for i := 0; i < n && d < most; i++ {
		d *= 2
	}
	return min(d, most)
}

func (t rateLimitTransport) waitLimit(ctx context.Context) (time.Duration, string) {
	deadline, _ := ctx.Deadline()
	left := deadline.Sub(t.now())
	return left, fmt.Sprintf("the %s left before this operation's deadline", left.Round(time.Second))
}

func tooLongToWait(req *http.Request, resp *http.Response, wait time.Duration, what, why string) *refusedWaitError {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if err == nil {
		err = k0rdent.CheckResponse(resp, body)
	}
	return &refusedWaitError{what: what, method: req.Method, path: req.URL.EscapedPath(), wait: wait, limit: why, answer: err}
}

func fullJitter(d time.Duration) time.Duration {
	return jitterUpTo(d, rand.N[time.Duration])
}

func jitterUpTo(d time.Duration, draw func(time.Duration) time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return draw(d + 1)
}

func retryAfter(h http.Header, now time.Time) (time.Duration, bool) {
	return behavior.ParseRetryAfter(h.Get("Retry-After"), now)
}

func sleepOrCancel(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type rateLimitTransport struct {
	base http.RoundTripper

	retries int

	backoffBase, backoffCap time.Duration

	now    func() time.Time
	jitter func(time.Duration) time.Duration
	sleep  func(context.Context, time.Duration) error

	stamp func(*http.Request) (*http.Request, error)

	hold *mintHold
}

const (
	whyRateLimited = "rate limited"
	whyUnavailable = "service unavailable"
	whyGateway     = "no answer through the gateway"
	whyDropped     = "connection dropped before an answer"
	whyNoToken     = "no usable answer to the token request"
)

func (t rateLimitTransport) waitAfterAnswer(ctx context.Context, req *http.Request, resp *http.Response, what string, attempt int) (giveBack bool, err error) {
	wait, asked := retryAfter(resp.Header, t.now())
	asked = asked && wait > 0
	if asked {
		limit, why := t.waitLimit(ctx)
		if wait >= limit {
			refusal := tooLongToWait(req, resp, wait, what, why)
			t.stopAtDeadline(ctx, wait, refusal)
			return false, refusal
		}
		if spread := t.jitter(t.backoffBase); spread < limit-wait {
			wait += spread
		}
	} else {
		wait = t.jitter(t.backoff(attempt))
		if t.stopsAtDeadline(ctx, wait) {
			return true, nil
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		tflog.Trace(ctx, "could not drain a retried response", withRequestID(map[string]any{nameError: redactDiagnosticText(err.Error())}, resp, nil))
	}
	_ = resp.Body.Close()
	answer := k0rdent.CheckResponse(resp, body)

	logWait(ctx, what+", waiting before retrying", wait, withRequestID(map[string]any{
		nameStatus:       resp.StatusCode,
		nameMethod:       req.Method,
		"path":           redactDiagnosticText(req.URL.EscapedPath()),
		"wait":           wait.String(),
		"platform_asked": asked,
	}, resp, body))
	if err := t.sleep(ctx, wait); err != nil {
		return false, fmt.Errorf("stopped waiting to retry %s %s, which the platform had answered %w: %w",
			req.Method, req.URL.EscapedPath(), answer, err)
	}
	return false, nil
}

func (t rateLimitTransport) waitAfterDrop(ctx context.Context, req *http.Request, dropped error, attempt int) error {
	wait := t.jitter(t.backoff(attempt))
	if t.stopsAtDeadline(ctx, wait) {
		return dropped
	}
	return t.sleepAfterDrop(ctx, req, dropped, wait)
}

func (t rateLimitTransport) sleepAfterDrop(ctx context.Context, req *http.Request, dropped error, wait time.Duration) error {
	what := whyDropped
	if operation, _ := k0rdent.OperationIDFromContext(ctx); operation == mintTokenOperation {
		what = whyNoToken
	}
	logWait(ctx, what+", waiting before retrying", wait, requestAttemptFields(map[string]any{
		nameMethod: req.Method,
		"path":     redactDiagnosticText(req.URL.EscapedPath()),
		"wait":     wait.String(),
		nameError:  redactDiagnosticText(dropped.Error()),
	}, req))
	if err := t.sleep(ctx, wait); err != nil {
		return fmt.Errorf("stopped waiting to retry %s %s after %w: %w", req.Method, req.URL.EscapedPath(), dropped, err)
	}
	return nil
}

func logWait(ctx context.Context, msg string, wait time.Duration, fields map[string]any) {
	if wait > time.Minute {
		tflog.Warn(ctx, msg, fields)
		return
	}
	tflog.Info(ctx, msg, fields)
}

// mintHold remembers when the next token request may go out after an operation
// gave up on one because its own deadline was too close. The operations that
// were waiting on it then ask in turn, and none of them asks early.
type mintHold struct {
	mu      sync.Mutex
	until   time.Time
	refusal *refusedWaitError // the platform's request to wait, or nil for the provider's own backoff
}

func (h *mintHold) set(until time.Time, refusal *refusedWaitError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.until, h.refusal = until, refusal
}

func (h *mintHold) get() (time.Time, *refusedWaitError) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.until, h.refusal
}

// stopAtDeadline records that a request ended because its operation has less
// than wait left. refusal is set when the platform asked for that wait.
func (t rateLimitTransport) stopAtDeadline(ctx context.Context, wait time.Duration, refusal *refusedWaitError) {
	k0rdent.ReportDeadlineStop(ctx)
	if operation, _ := k0rdent.OperationIDFromContext(ctx); operation == mintTokenOperation {
		t.hold.set(t.now().Add(wait), refusal)
	}
}

// stopsAtDeadline reports whether the operation ends before wait does, and
// records that its deadline is what stopped the request.
func (t rateLimitTransport) stopsAtDeadline(ctx context.Context, wait time.Duration) bool {
	deadline, ok := ctx.Deadline()
	if !ok || wait < deadline.Sub(t.now()) {
		return false
	}
	t.stopAtDeadline(ctx, wait, nil)
	return true
}
