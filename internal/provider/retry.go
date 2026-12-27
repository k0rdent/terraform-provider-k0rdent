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

// A 429 says nothing was acted on. An ambiguous 5xx or drop doesn't.
// In-flight writes go by name, which can be reused between sends.
// A 401 from a revoked credential looks like an expired token.
// Sending before Retry-After counts against the window. Jitter spreads concurrent retries.
type rateLimitTransport struct {
	base http.RoundTripper

	// Six full backoffs span the platform's 60-second rate limit window.
	retries int

	backoffBase, backoffCap time.Duration

	// Cap Retry-After without a request deadline so a misconfigured wait surfaces.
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
	// The probe's own mint carries its context, and is sent.
	if slot, probe := ctx.Value(stampProbeKey{}).(*string); probe && operation != mintTokenOperation {
		*slot = req.Header.Get("Authorization")
		return nil, errStampProbe
	}
	confirm, held := ctx.Value(confirmKey{}).(func(context.Context) error)
	// Confirming a deferred mint would deadlock on the token that mint is fetching.
	if !held || operation == mintTokenOperation ||
		req.Method == http.MethodGet || req.Method == http.MethodHead {
		confirm = nil
	}

	for attempt := 0; ; attempt++ {
		resp, err := t.base.RoundTrip(req)
		if err != nil {
			if confirm != nil || !t.mayResend(req, attempt) || !droppedConnection(ctx, req, err) {
				return resp, err
			}
			if waitErr := t.waitAfterDrop(ctx, req, err, attempt); waitErr != nil {
				return nil, waitErr
			}
		} else {
			what, retry := retryable(req.Method, operation, resp.StatusCode)
			// A held write is resent only on what says nothing was done: a 429,
			// or a 503 retryable resends. Never on a POST's generic 503.
			if confirm != nil && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable {
				retry = false
			}
			if !retry || !t.mayResend(req, attempt) {
				return resp, nil
			}
			giveBack, err := t.waitAfterAnswer(ctx, req, resp, what, attempt)
			if err != nil {
				return nil, err
			}
			if giveBack {
				return resp, nil
			}
			if confirm != nil {
				if err := confirm(ctx); err != nil {
					return nil, fmt.Errorf("the platform deferred %s %s, and the read before sending it again "+
						"stopped it: %w", req.Method, req.URL.EscapedPath(), err)
				}
			}
		}

		// The wait, or the read before a held resend, may have outlasted the
		// token the first attempt carried.
		if t.stamp != nil {
			stamped, stampErr := t.stamp(req)
			if stampErr != nil {
				return nil, stampErr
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
	}
}

type stampProbeKey struct{}

var errStampProbe = errors.New("stamp probe, not sent")

// stampWith lets t give each resend a live bearer from client's token cache,
// which a wait here can outlast. The client can't be reached from here, so a
// resend runs its authenticating transport again on a copy without its
// Authorization header, and that comes back down to this layer, which reads the
// header and sends nothing. A 401 is still never resent.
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
		// Only a request the client stamped. The mint carries none, and
		// probing it would wait on the very mint it is.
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
	// A body that was sent can only be sent again through GetBody.
	return attempt < t.retries && (req.Body == nil || req.GetBody != nil)
}

type confirmKey struct{}

const mintTokenOperation = "mintToken"

// confirmBeforeResend marks ctx so the transport resends a write made under it
// only after a deferral, and only once confirm, a fresh read of the object the
// write is for, passes.
func confirmBeforeResend(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(ctx, confirmKey{}, confirm)
}

// unanswered is a write's answer that doesn't say what the platform did.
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

// waitAfterAnswer sleeps out a deferral. It hands the response back instead
// when the wait would end past the deadline, since the platform's own answer
// says more than a deadline error.
func (t rateLimitTransport) waitAfterAnswer(ctx context.Context, req *http.Request, resp *http.Response, what string, attempt int) (giveBack bool, err error) {
	wait, asked := retryAfter(resp.Header, t.now())
	// A wait of nothing names no moment worth coming back at, and every apply
	// that read it would come back at the same one.
	asked = asked && wait > 0
	if asked {
		limit, why := t.waitLimit(ctx)
		if wait > limit {
			return false, tooLongToWait(req, resp, wait, what, why)
		}
		// The spread is dropped rather than trimmed when it won't fit: a retry
		// that lands on the deadline loses the platform's answer.
		if spread := t.jitter(t.backoffBase); wait+spread <= limit {
			wait += spread
		}
	} else {
		wait = t.jitter(t.backoff(attempt))
		if t.pastDeadline(ctx, wait) {
			return true, nil
		}
	}

	// Keep the platform's error for the log and for a cancelled wait, then
	// drain the rest so the connection can be reused.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err == nil {
		_, err = io.Copy(io.Discard, resp.Body)
	}
	if err != nil {
		tflog.Trace(ctx, "could not drain a retried response", map[string]any{"error": redactDiagnosticText(err.Error())})
	}
	_ = resp.Body.Close()
	answer := k0rdent.CheckResponse(resp, body)

	logWait(ctx, what+", waiting before retrying", wait, withRequestID(map[string]any{
		"status":         resp.StatusCode,
		"method":         req.Method,
		"path":           req.URL.EscapedPath(),
		"wait":           wait.String(),
		"platform_asked": asked,
		"attempt":        attempt + 1,
	}, resp, body))
	if err := t.sleep(ctx, wait); err != nil {
		return false, fmt.Errorf("stopped waiting to retry %s %s, which the platform had answered %w: %w",
			req.Method, req.URL.EscapedPath(), answer, err)
	}
	return false, nil
}

// waitAfterDrop sleeps out a dropped connection on the transport's own
// schedule, and returns the drop itself when waiting would end past the
// deadline.
func (t rateLimitTransport) waitAfterDrop(ctx context.Context, req *http.Request, dropped error, attempt int) error {
	wait := t.jitter(t.backoff(attempt))
	if t.pastDeadline(ctx, wait) {
		return dropped
	}
	logWait(ctx, whyDropped+", waiting before retrying", wait, map[string]any{
		"method":  req.Method,
		"path":    req.URL.EscapedPath(),
		"wait":    wait.String(),
		"attempt": attempt + 1,
		"error":   redactDiagnosticText(dropped.Error()),
	})
	if err := t.sleep(ctx, wait); err != nil {
		return fmt.Errorf("stopped waiting to retry %s %s after %w: %w", req.Method, req.URL.EscapedPath(), dropped, err)
	}
	return nil
}

// logWait says a retry is waiting, at Info, and at Warn once the wait passes a
// minute.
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

// droppedConnection is a connection that closed or reset before an answer. A
// cancelled or expired run is not a drop, whatever the error says.
func droppedConnection(ctx context.Context, req *http.Request, err error) bool {
	if ctx.Err() != nil || !idempotentMethod(req.Method) {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// What the debug log and a refused wait call each retried status.
const (
	whyRateLimited = "rate limited"
	whyUnavailable = "service unavailable"
	whyGateway     = "no answer through the gateway"
	whyDropped     = "connection dropped before an answer"
)

// retryable says whether a response is a deferral rather than an answer, and
// names it for the log. operation is "" for a request the generated client
// didn't make.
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

// idempotentMethod is a method RFC 9110 calls idempotent and the API uses.
func idempotentMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

// post503Decisions is the decision on every POST and PATCH whose 503 the
// contract describes in its own words, keyed by operation id. The rest carry
// the generic ServiceUnavailable, and are reported at once.
//
// The contract carries no machine-readable mark for a 503 that's safe to
// resend, only prose, so this can't be generated. TestEveryPostAndPatch503IsDecided
// keeps it from drifting, and keeps every `says` a quote of the contract.
var post503Decisions = map[string]post503Decision{
	// The bounded wait on the VPC's row lock ran out, or a serialization
	// failure or deadlock.
	"createVPCPeering": {
		says:    "NOTHING was written: no peering was created, so unlike the `504` below this is safe to retry as-is.",
		resends: true,
	},
	// The project or the quota service couldn't be asked before the store was
	// placed.
	"createFileStore": {
		says:    "nothing was written, retry.",
		resends: true,
	},
	"updateFileStore": {
		says:    "nothing was changed, retry.",
		resends: true,
	},
	// A PATCH carries the whole of what it changes, so the same request asks
	// for the same thing again.
	"updateCluster": {
		says:    "nothing was changed, retry.",
		resends: true,
	},
	// A dependency of the create, placement included, couldn't answer.
	"createCluster": {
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

// post503Decision is one operation's entry in post503Decisions. Exactly one of
// resends and refused is set.
type post503Decision struct {
	// says is the contract's own sentence the decision stands on, quoted with
	// its line breaks folded to spaces.
	says string

	// resends says the 503 is waited out.
	resends bool

	// refused says why a 503 the contract calls retryable isn't retried here.
	refused string
}

// backoff is the ceiling for the nth header-less retry.
func (t rateLimitTransport) backoff(attempt int) time.Duration {
	d := t.backoffBase
	for i := 0; i < attempt && d < t.backoffCap; i++ {
		d *= 2
	}
	return min(d, t.backoffCap)
}

// waitLimit is the longest Retry-After worth honouring.
func (t rateLimitTransport) waitLimit(ctx context.Context) (time.Duration, string) {
	if deadline, ok := ctx.Deadline(); ok {
		left := deadline.Sub(t.now())
		return left, fmt.Sprintf("the %s left before this operation's deadline", left.Round(time.Second))
	}
	return t.maxWait, fmt.Sprintf("the %s this provider waits at most", t.maxWait)
}

// tooLongToWait keeps the platform's own error, request id included, inside the
// one that names the wait.
func tooLongToWait(req *http.Request, resp *http.Response, wait time.Duration, what, why string) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if err == nil {
		err = k0rdent.CheckResponse(resp, body)
	}
	return &refusedWaitError{what: what, method: req.Method, path: req.URL.EscapedPath(), wait: wait, limit: why, answer: err}
}

// refusedWaitError is a deferral the transport wouldn't wait out. A type, so a
// diagnostic built from the platform's answer can still say how long each side
// would wait.
type refusedWaitError struct {
	what, method, path string
	wait               time.Duration
	limit              string
	answer             error
}

func (e *refusedWaitError) Error() string {
	return fmt.Sprintf("%s on %s %s: %s: %v", e.what, e.method, e.path, e.waits(), e.answer)
}

func (e *refusedWaitError) Unwrap() error { return e.answer }

func (e *refusedWaitError) waits() string {
	return fmt.Sprintf("the platform asked for a wait of %s, longer than %s", e.wait, e.limit)
}

func fullJitter(d time.Duration) time.Duration {
	return jitterUpTo(d, rand.N[time.Duration])
}

// jitterUpTo is fullJitter with the draw passed in, so a test can seed it.
func jitterUpTo(d time.Duration, draw func(time.Duration) time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return draw(d + 1)
}

// retryAfter reads the header in both forms the specification allows, a count
// of seconds and an HTTP date. A date already past means now, since a second of
// clock skew against the gateway isn't worth failing a run over.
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

// sleepOrCancel lets Ctrl-C work during a throttled apply.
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

// RetriedStatuses is every status some request is retried on, in order, read
// from retryable itself so docs/known-limitations.md is held to what the
// provider does. A DELETE isn't asked about: destroy_rule_internal_test.go
// keeps it to the destroy path.
func RetriedStatuses() []int {
	var out []int
	for status := 100; status < 600; status++ {
		for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPut,
			http.MethodPost, http.MethodPatch} {
			if _, ok := retryable(method, "", status); ok {
				out = append(out, status)
				break
			}
		}
	}
	return out
}
