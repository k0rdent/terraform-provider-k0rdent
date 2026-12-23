package provider

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type requestAttemptResult struct {
	attempt    k0rdent.RequestAttempt
	responseID string
}

func recordRequestAttempt(req *http.Request, resp *http.Response) requestAttemptResult {
	result := requestAttemptResult{attempt: k0rdent.RequestAttemptFrom(req)}
	if resp != nil {
		resp.Request = req
		result.responseID = k0rdent.RequestIDFromHeader(resp.Header)
	}
	return result
}

func (r requestAttemptResult) failure(err error) error {
	return k0rdent.WithRequestFailure(err, r.attempt, r.responseID)
}

func answeredPhrase(resp *http.Response) string {
	switch resp.StatusCode {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return "the platform deferred"
	}
	return "the platform answered " + resp.Status + " to"
}

func withEarlierAttempts(err error, earlier []string) error {
	var stopped resendStopped
	if len(earlier) > 0 && errors.As(err, &stopped) {
		stopped.earlier = strings.Join(earlier, ", ")
		return stopped
	}
	return err
}

type earlierAttemptsKey struct{}

func answerWithEarlierAttempts(resp *http.Response, earlier []string) *http.Response {
	if resp == nil || len(earlier) == 0 {
		return resp
	}
	req := resp.Request
	if req == nil {
		req = new(http.Request)
	}
	ctx := context.WithValue(req.Context(), earlierAttemptsKey{}, strings.Join(earlier, ", "))
	resp.Request = req.WithContext(ctx)
	return resp
}

func earlierAttemptsFrom(resp *http.Response) string {
	if resp == nil || resp.Request == nil {
		return ""
	}
	earlier, ok := resp.Request.Context().Value(earlierAttemptsKey{}).(string)
	if !ok {
		return ""
	}
	return earlier
}

func rememberEarlierAttempt(earlier []string, resp *http.Response, err error) []string {
	switch {
	case err != nil:
		return append(earlier, err.Error())
	case resp != nil && resp.StatusCode != http.StatusTooManyRequests:
		return append(earlier, resp.Status)
	default:
		return earlier
	}
}
