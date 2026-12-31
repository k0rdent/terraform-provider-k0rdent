package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const defaultRetryBudget = 5 * time.Minute

func newRateLimitTransport(base http.RoundTripper) rateLimitTransport {
	return rateLimitTransport{
		base:        base,
		retries:     6,
		backoffBase: time.Second,
		backoffCap:  30 * time.Second,
		now:         time.Now,
		jitter:      fullJitter,
		sleep:       sleepOrCancel,
		hold:        new(mintHold),
	}
}

type noResendKey struct{}

// withoutResend gives each request under ctx one attempt. A token request
// keeps its retries, since other operations can be waiting on it.
func withoutResend(ctx context.Context) context.Context {
	return context.WithValue(ctx, noResendKey{}, true)
}

func (t rateLimitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.base == nil {
		return nil, errNoBase("retry layer")
	}
	if _, ok := req.Context().Deadline(); ok {
		return t.roundTrip(req)
	}
	ctx, cancel := context.WithDeadline(req.Context(), t.now().Add(defaultRetryBudget))
	resp, err := t.roundTrip(req.WithContext(ctx))
	if err != nil || resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		cancel()
		return resp, err
	}
	// Keep the budget active while the caller reads the final answer.
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

func (t rateLimitTransport) roundTrip(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	if budget, ok := ctx.Value(planSignInKey{}).(*planSignInBudget); ok {
		if operation, _ := k0rdent.OperationIDFromContext(ctx); operation == mintTokenOperation {
			return t.mintForPlan(req, budget)
		}
	}
	return t.retryRequest(req)
}

func (t rateLimitTransport) retryRequest(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	operation, _ := k0rdent.OperationIDFromContext(ctx)
	if slot, probe := ctx.Value(stampProbeKey{}).(*string); probe && operation != mintTokenOperation {
		*slot = req.Header.Get("Authorization")
		return nil, errStampProbe
	}
	ctx = k0rdent.WithRequestOperation(ctx, operation)
	req = req.WithContext(ctx)

	if operation == mintTokenOperation {
		if err := t.awaitMintHold(ctx, req); err != nil {
			return nil, err
		}
	}

	if ctx.Value(noResendKey{}) != nil && operation != mintTokenOperation {
		t.retries = 0
	}

	var earlier []string
	var last requestAttemptResult
	for attempt := 0; ; attempt++ {
		checked, err := t.verifyAttempt(ctx, attempt, req, operation)
		if err != nil {
			return nil, last.failure(withEarlierAttempts(err, earlier))
		}
		req = checked
		sent := k0rdent.NextRequestAttempt(req)
		resp, err := t.sendAttempt(sent, operation)
		last = recordRequestAttempt(sent, resp)
		noteDeleteAnswer(ctx, sent, resp, err)
		retry, waitErr := t.waitToResend(ctx, sent, resp, err, attempt)
		if waitErr != nil {
			return nil, last.failure(withEarlierAttempts(waitErr, earlier))
		}
		if !retry {
			return answerWithEarlierAttempts(resp, earlier), last.failure(err)
		}
		earlier = rememberEarlierAttempt(earlier, resp, err)
		req, err = t.requestForResend(req)
		if err != nil {
			return nil, last.failure(err)
		}
	}
}

// sendAttempt sends one attempt. A token answer is read whole here, so a body
// cut off on the way can be retried before the client decodes it.
func (t rateLimitTransport) sendAttempt(req *http.Request, operation string) (*http.Response, error) {
	if operation != mintTokenOperation {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithTimeout(req.Context(), mintAttemptTimeout)
	defer cancel()
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	timedOut := func() bool { return ctx.Err() != nil && req.Context().Err() == nil }
	if err != nil || resp == nil || resp.Body == nil {
		if err != nil && timedOut() {
			err = errMintTimeout
		}
		return resp, err
	}
	raw, readErr := io.ReadAll(resp.Body)
	if readErr != nil && timedOut() {
		readErr = errMintTimeout
	}
	resp.Body = newMintBody(resp.Body, raw, readErr)
	return resp, nil
}

func (t rateLimitTransport) waitToResend(ctx context.Context, req *http.Request, resp *http.Response, sendErr error, attempt int) (bool, error) {
	operation, _ := k0rdent.OperationIDFromContext(ctx)
	if sendErr != nil && operation == getClusterKubeconfigOperation {
		return false, nil
	}
	confirm := resendConfirmation(ctx, req, operation)
	unansweredDelete, tracked := trackUnansweredDelete(ctx, req, resp, sendErr, operation)
	held := confirm != nil && !tracked
	if done, err := t.confirmUnansweredDelete(ctx, resp, unansweredDelete && !t.mayResend(req, attempt)); done {
		return false, err
	}
	if sendErr != nil {
		if held {
			return false, nil
		}
		return t.droppedRetry(ctx, req, sendErr, confirm, attempt)
	}
	if cause := unreadableMint(resp); ctx.Err() == nil && mintInterrupted(cause) {
		return t.retryUnreadableMint(ctx, req, resp, cause, attempt)
	}

	what, retry := t.answerRetry(req, resp, operation, held, attempt)
	if !retry {
		return false, nil
	}
	giveBack, err := t.waitAfterAnswer(ctx, req, resp, what, attempt)
	if giveBack {
		if done, confirmErr := t.confirmUnansweredDelete(ctx, resp, unansweredDelete); done {
			return false, confirmErr
		}
		return false, err
	}
	if err != nil {
		return false, err
	}
	return true, confirmResend(ctx, req, confirm, resp.StatusCode, answeredPhrase(resp))
}

func trackUnansweredDelete(ctx context.Context, req *http.Request, resp *http.Response, sendErr error, operation string) (bool, bool) {
	history, tracked := ctx.Value(resendUnansweredKey{}).(*resendHistory)
	unanswered := req.Method == http.MethodDelete && operation != mintTokenOperation && gatewayOrDrop(resp, sendErr)
	if history != nil && unanswered {
		history.unanswered = true
	}
	return unanswered, tracked
}

func (t rateLimitTransport) droppedRetry(ctx context.Context, req *http.Request, sendErr error,
	confirm func(context.Context) error, attempt int) (bool, error) {
	if !t.mayResend(req, attempt) || !droppedConnection(ctx, req, sendErr) {
		return false, nil
	}
	if err := t.waitAfterDrop(ctx, req, sendErr, attempt); err != nil {
		return true, err
	}
	answered := fmt.Sprintf("the connection dropped (%v) before the platform answered", sendErr)
	return true, confirmResend(ctx, req, confirm, 0, answered)
}

func (t rateLimitTransport) answerRetry(req *http.Request, resp *http.Response, operation string,
	held bool, attempt int) (string, bool) {
	what, retry := retryable(req.Method, operation, resp.StatusCode)
	// A held write can be retried here only after a deferral. See ADR 3.
	if !retry || !t.mayResend(req, attempt) ||
		(held && resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode != http.StatusServiceUnavailable) {
		return "", false
	}
	return what, true
}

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

func (t rateLimitTransport) mintForPlan(req *http.Request, budget *planSignInBudget) (*http.Response, error) {
	parent := req.Context()
	left := planSignInLimit - time.Duration(budget.spent.Load())
	if left <= 0 {
		k0rdent.ReportDeadlineStop(parent)
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errPlanSignInLimit
	}
	start := t.now()
	ctx, cancel := context.WithDeadlineCause(parent, start.Add(left), errPlanSignInLimit)
	defer cancel()
	resp, err := t.retryRequest(req.WithContext(ctx))
	if err == nil && resp != nil && resp.StatusCode == http.StatusOK && unreadableMint(resp) == nil {
		budget.spent.Store(0)
	} else {
		budget.spent.Add(int64(t.now().Sub(start)))
	}
	if context.Cause(ctx) == errPlanSignInLimit {
		k0rdent.ReportDeadlineStop(parent)
	}
	return resp, err
}

// retryUnreadableMint waits to repeat a token request whose 200 can't be
// decoded. Without a retry left, the caller gets the answer to report.
func (t rateLimitTransport) retryUnreadableMint(ctx context.Context, req *http.Request, resp *http.Response, cause error, attempt int) (bool, error) {
	if !t.mayResend(req, attempt) {
		return false, nil
	}
	wait := t.jitter(t.backoff(attempt))
	if t.stopsAtDeadline(ctx, wait) {
		return false, nil
	}
	_ = resp.Body.Close()
	return true, t.sleepAfterDrop(ctx, req, cause, wait)
}
