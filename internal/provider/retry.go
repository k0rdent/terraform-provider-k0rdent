package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type rateLimitTransport struct {
	base http.RoundTripper

	retries int

	backoffBase, backoffCap time.Duration

	maxWait time.Duration

	now    func() time.Time
	jitter func(time.Duration) time.Duration
	sleep  func(context.Context, time.Duration) error

	stamp func(*http.Request) (*http.Request, error)
}

func newRateLimitTransport(base http.RoundTripper) rateLimitTransport {
	return rateLimitTransport{
		base:        base,
		retries:     6,
		backoffBase: time.Second,
		backoffCap:  30 * time.Second,
		maxWait:     5 * time.Minute,
		now:         time.Now,
		jitter:      fullJitter,
		sleep:       sleepOrCancel,
	}
}

func (t rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, errNoBase("retry layer")
	}
	ctx := req.Context()
	operation, _ := k0rdent.OperationIDFromContext(ctx)
	if slot, probe := ctx.Value(stampProbeKey{}).(*string); probe && operation != mintTokenOperation {
		*slot = req.Header.Get("Authorization")
		return nil, errStampProbe
	}
	confirm, held := ctx.Value(confirmKey{}).(func(context.Context) error)
	// Confirming a deferred mint would wait on the same token.
	if !held || operation == mintTokenOperation ||
		req.Method == http.MethodGet || req.Method == http.MethodHead {
		confirm = nil
	}

	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		retry, waitErr := t.waitToResend(ctx, req, resp, err, operation, confirm, attempt)
		if waitErr != nil {
			return nil, waitErr
		}
		if !retry {
			return resp, err
		}
		req, err = t.requestForResend(req)
		if err != nil {
			return nil, err
		}
	}
}

func (t rateLimitTransport) waitToResend(ctx context.Context, req *http.Request, resp *http.Response, sendErr error, operation string, confirm func(context.Context) error, attempt int) (bool, error) {
	_, anyAnswer := ctx.Value(resendUnansweredKey{}).(bool)
	held := confirm != nil && !anyAnswer
	if sendErr != nil {
		if held || !t.mayResend(req, attempt) || !droppedConnection(ctx, req, sendErr) {
			return false, nil
		}
		if err := t.waitAfterDrop(ctx, req, sendErr, attempt); err != nil {
			return true, err
		}
		return true, confirmResend(ctx, req, confirm, 0, fmt.Sprintf("the connection dropped (%v) before the platform answered", sendErr))
	}

	what, retry := retryable(req.Method, operation, resp.StatusCode)
	// A held write can be retried here only after a deferral. See ADR 3.
	if !retry || !t.mayResend(req, attempt) ||
		(held && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return false, nil
	}
	giveBack, err := t.waitAfterAnswer(ctx, req, resp, what, attempt)
	if err != nil || giveBack {
		return false, err
	}
	answered := "the platform deferred"
	if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
		answered = "the platform answered " + resp.Status + " to"
	}
	return true, confirmResend(ctx, req, confirm, resp.StatusCode, answered)
}

type resendStopped struct {
	answered, method, path string
	status                 int
	err                    error
}

func (e resendStopped) Error() string {
	return fmt.Sprintf("%s %s %s, and the read before sending it again stopped it: %v", e.answered, e.method, e.path, e.err)
}

func (e resendStopped) Unwrap() error { return e.err }

func confirmResend(ctx context.Context, req *http.Request, confirm func(context.Context) error, status int, answered string) error {
	if confirm == nil {
		return nil
	}
	if err := confirm(ctx); err != nil {
		return resendStopped{answered: answered, method: req.Method, path: req.URL.EscapedPath(), status: status, err: err}
	}
	return nil
}

func (t rateLimitTransport) requestForResend(req *http.Request) (*http.Request, error) {
	if t.stamp != nil {
		stamped, err := t.stamp(req)
		if err != nil {
			return nil, err
		}
		req = stamped
	}
	if req.GetBody != nil {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		req.Body = body
	}
	return req, nil
}

type stampProbeKey struct{}

var errStampProbe = errors.New("stamp probe, not sent")

func (t *rateLimitTransport) stampWith(client *k0rdent.ClientWithResponses) {
	inner, ok := client.ClientInterface.(*k0rdent.Client)
	if !ok {
		return
	}
	doer, ok := inner.Client.(*http.Client)
	if !ok || doer.Transport == nil {
		return
	}
	auth := doer.Transport
	t.stamp = func(req *http.Request) (*http.Request, error) {
		if req.Header.Get("Authorization") == "" {
			return req, nil
		}
		var bearer string
		probe := req.Clone(context.WithValue(req.Context(), stampProbeKey{}, &bearer))
		probe.Header.Del("Authorization")
		if _, err := auth.RoundTrip(probe); !errors.Is(err, errStampProbe) {
			if err == nil {
				err = errors.New("the client sent a request meant only to take a token")
			}
			return nil, err
		}
		if bearer == "" {
			return req, nil
		}
		out := req.Clone(req.Context())
		out.Header.Set("Authorization", bearer)
		return out, nil
	}
}

func (t rateLimitTransport) mayResend(req *http.Request, attempt int) bool {
	return attempt < t.retries && (req.Body == nil || req.GetBody != nil)
}

type confirmKey struct{}

const mintTokenOperation = "mintToken"

func confirmBeforeResend(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(ctx, confirmKey{}, confirm)
}

type resendUnansweredKey struct{}

func confirmBeforeAnyResend(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(confirmBeforeResend(ctx, confirm), resendUnansweredKey{}, true)
}

func confirmHeldWrite(ctx context.Context) error {
	if confirm, ok := ctx.Value(confirmKey{}).(func(context.Context) error); ok {
		return confirm(ctx)
	}
	return nil
}

func unanswered(resp *http.Response, err error) bool {
	if err != nil || resp == nil {
		return true
	}
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func (t rateLimitTransport) waitAfterAnswer(ctx context.Context, req *http.Request, resp *http.Response, what string, attempt int) (giveBack bool, err error) {
	wait, asked := retryAfter(resp.Header, t.now())
	asked = asked && wait > 0
	if asked {
		limit, why := t.waitLimit(ctx)
		if wait > limit {
			return false, tooLongToWait(req, resp, wait, what, why)
		}
		if spread := t.jitter(t.backoffBase); wait+spread <= limit {
			wait += spread
		}
	} else {
		wait = t.jitter(t.backoff(attempt))
		if t.pastDeadline(ctx, wait) {
			return true, nil
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
	}
	if err != nil {
		tflog.Trace(ctx, "could not drain a retried response", map[string]any{nameError: redactDiagnosticText(err.Error())})
	}
	_ = resp.Body.Close()
	answer := k0rdent.CheckResponse(resp, body)

	logWait(ctx, what+", waiting before retrying", wait, withRequestID(map[string]any{
		nameStatus:       resp.StatusCode,
		nameMethod:       req.Method,
		"path":           req.URL.EscapedPath(),
		"wait":           wait.String(),
		"platform_asked": asked,
		nameAttempt:      attempt + 1,
	}, resp, body))
	if err := t.sleep(ctx, wait); err != nil {
		return false, fmt.Errorf("stopped waiting to retry %s %s, which the platform had answered %w: %w",
			req.Method, req.URL.EscapedPath(), answer, err)
	}
	return false, nil
}

func (t rateLimitTransport) waitAfterDrop(ctx context.Context, req *http.Request, dropped error, attempt int) error {
	wait := t.jitter(t.backoff(attempt))
	if t.pastDeadline(ctx, wait) {
		return dropped
	}
	logWait(ctx, whyDropped+", waiting before retrying", wait, map[string]any{
		nameMethod:  req.Method,
		"path":      req.URL.EscapedPath(),
		"wait":      wait.String(),
		nameAttempt: attempt + 1,
		nameError:   redactDiagnosticText(dropped.Error()),
	})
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

func (t rateLimitTransport) pastDeadline(ctx context.Context, wait time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return ok && wait > deadline.Sub(t.now())
}

func gatewayOrDrop(resp *http.Response, err error) bool {
	if err != nil {
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
	}
	return resp != nil && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
}

func droppedConnection(ctx context.Context, req *http.Request, err error) bool {
	if ctx.Err() != nil || !idempotentMethod(req.Method) {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

const (
	whyRateLimited = "rate limited"
	whyUnavailable = "service unavailable"
	whyGateway     = "no answer through the gateway"
	whyDropped     = "connection dropped before an answer"
)

func retryable(method, operation string, status int) (string, bool) {
	switch status {
	case http.StatusTooManyRequests:
		return whyRateLimited, true
	case http.StatusServiceUnavailable:
		if idempotentMethod(method) || post503Decisions[operation].resends {
			return whyUnavailable, true
		}
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		if idempotentMethod(method) {
			return whyGateway, true
		}
	}
	return "", false
}

func idempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// Keep the operation-specific 503 decisions tied to explicit contract prose. See ADR 3.
var post503Decisions = map[string]post503Decision{
	operationCreateVPCPeering: {
		says:    "NOTHING was written: no peering was created, so unlike the `504` below this is safe to retry as-is.",
		resends: true,
	},
	"createFileStore": {
		says:    "nothing was written, retry.",
		resends: true,
	},
	"updateFileStore": {
		says:    "nothing was changed, retry.",
		resends: true,
	},
	"updateCluster": {
		says:    "nothing was changed, retry.",
		resends: true,
	},
	operationCreateCluster: {
		says: "A dependency is unavailable; retry later.",
		refused: "the contract doesn't say nothing was written, and one of its causes, a placement " +
			"lookup that isn't configured, never clears, so a resend could only wait it out",
	},
	"scaleInstanceGroup": {
		says: "Nothing is written. Retry",
		refused: "the service also answers 503 there for causes that never clear, so the instance " +
			"group resource retries it itself for a short window, and a retry here as well would " +
			"multiply that window",
	},
}

type post503Decision struct {
	says string

	resends bool

	refused string
}

func (t rateLimitTransport) backoff(attempt int) time.Duration {
	d := t.backoffBase
	for i := 0; i < attempt && d < t.backoffCap; i++ {
		d *= 2
	}
	return min(d, t.backoffCap)
}

func (t rateLimitTransport) waitLimit(ctx context.Context) (time.Duration, string) {
	if deadline, ok := ctx.Deadline(); ok {
		left := deadline.Sub(t.now())
		return left, fmt.Sprintf("the %s left before this operation's deadline", left.Round(time.Second))
	}
	return t.maxWait, fmt.Sprintf("the %s this provider waits at most", t.maxWait)
}

func tooLongToWait(req *http.Request, resp *http.Response, wait time.Duration, what, why string) error {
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
	raw := h.Get("Retry-After")
	if raw == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 0 {
			return 0, false
		}
		if secs > int(math.MaxInt64/int64(time.Second)) {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	when, err := http.ParseTime(raw)
	if err != nil {
		return 0, false
	}
	if d := when.Sub(now); d > 0 {
		return d, true
	}
	return 0, true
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
