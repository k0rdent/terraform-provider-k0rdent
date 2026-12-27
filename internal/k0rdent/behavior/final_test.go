package behavior_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Under WithFinalAnswers, a refusal read in full as the caller's context
// ends is the platform's answer: the read returns it with its error alone,
// and FinalRefusalReceived reports it. A transient status a retry would have
// replaced, or the same read outside a final readback, is still cut.
func TestAFinalReadbackKeepsACompleteRefusalAsTheContextEnds(t *testing.T) {
	policy := behavior.DefaultRetryPolicy()
	policy.Retries = 0
	for _, tc := range []finalRefusal{
		{name: "final 404", final: true, status: http.StatusNotFound, answered: true},
		{name: "final 403", final: true, status: http.StatusForbidden, answered: true},
		{name: "final 503", final: true, status: http.StatusServiceUnavailable},
		{name: "ordinary 404", status: http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.final {
				ctx = behavior.WithFinalAnswers(ctx)
			}
			answer, err := behavior.Exchange(ctx, policy, http.MethodGet, "read", func(context.Context) (*http.Response, error) {
				resp := jsonAnswer(tc.status, `{"error":{"code":1,"message":"refused"}}`)
				resp.Body = cancelOnClose{resp.Body, cancel}
				return resp, nil
			})
			tc.check(t, ctx, answer, err)
		})
	}
}

// finalRefusal is a read refused with status as its context ends. final
// marks it a final readback, and answered says the refusal is kept as the
// platform's answer.
type finalRefusal struct {
	name     string
	final    bool
	status   int
	answered bool
}

// check checks what the read returned. When answered, the read returns the
// refusal with its error alone and FinalRefusalReceived reports it. Otherwise the
// error carries the cancellation.
func (tc finalRefusal) check(t *testing.T, ctx context.Context, answer behavior.Response, err error) {
	t.Helper()
	var apiErr *k0rdent.APIError
	if ctx.Err() == nil || !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
		t.Fatalf("read returned %v with context error %v, want the %d", err, ctx.Err(), tc.status)
	}
	if errors.Is(err, context.Canceled) == tc.answered || behavior.FinalRefusalReceived(ctx) != tc.answered {
		t.Errorf("error %v, answered at stop = %t, want the answer kept = %t", err, behavior.FinalRefusalReceived(ctx), tc.answered)
	}
	if tc.answered && (answer.HTTP == nil || answer.HTTP.StatusCode != tc.status) {
		t.Errorf("answer = %+v, want the complete %d", answer, tc.status)
	}
}
