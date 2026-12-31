package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type unansweredDelete struct{ err error }

func (e unansweredDelete) Error() string { return e.err.Error() }

type requestIncompleteError struct{ err error }

func (e requestIncompleteError) Error() string {
	return "The request did not complete: " + e.err.Error()
}

func (e requestIncompleteError) Unwrap() error { return e.err }

func deleteLeftUnanswered(err error) bool {
	var stopped resendStopped
	var unanswered unansweredDelete
	return gatewayOrDrop(nil, err) || errors.As(err, &stopped) || errors.As(err, &unanswered)
}

func reportDeleteOutcome(ctx context.Context, diags *diag.Diagnostics, kind string, outcome error, report func()) bool {
	lost := reportLostDelete(ctx, diags, kind, outcome, false)
	if !lost && !errors.Is(outcome, errDeleteTargetGone) {
		report()
	}
	return lost
}

func reportDeleteAnswer(ctx context.Context, diags *diag.Diagnostics, kind string, answer error, report func()) bool {
	lost := reportLostDelete(ctx, diags, kind, answer, true)
	if !lost && !errors.Is(answer, errDeleteTargetGone) {
		report()
	}
	return lost
}

func reportLostDelete(ctx context.Context, diags *diag.Diagnostics, kind string, outcome error, isAnswer bool) bool {
	// A fresh gate read can establish absence even when the DELETE or
	// follow-up cancel never went out, or an earlier answer was lost.
	if errors.Is(outcome, errDeleteTargetGone) {
		return false
	}
	earlier, lost := lostDeleteAnswers(ctx, isAnswer)
	if !lost {
		return false
	}
	var stopped resendStopped
	switch {
	case errors.As(outcome, &stopped):
		stopped.earlier = strings.Join(earlier, ", ")
		attempt, id := k0rdent.RequestFailureIDs(outcome)
		outcome = k0rdent.WithRequestFailure(stopped, attempt, id)
	case len(earlier) > 0:
		ids := errorRequestIDs(outcome)
		if gatewayOrDrop(nil, outcome) {
			outcome = requestIncompleteError{outcome}
		}
		outcome = unansweredDelete{fmt.Errorf("%v; earlier attempts had unknown outcomes: %s%s",
			withoutInlineRequestID(outcome), strings.Join(earlier, ", "), ids)}
	}
	addLostDelete(diags, kind, outageSummary(ctx, kind), outcome)
	return true
}

func plainDeleteAnswer(resp *http.Response, raw []byte, err error) error {
	if err != nil {
		return err
	}
	return k0rdent.CheckResponse(resp, raw)
}

func deleteAnswerError(resp *http.Response, raw []byte, err error) error {
	if err != nil {
		return err
	}
	answer := k0rdent.CheckResponse(resp, raw)
	if earlier := earlierAttemptsFrom(resp); earlier != "" {
		return unansweredDelete{fmt.Errorf("%v; earlier attempts had unknown outcomes: %s", answer, earlier)}
	}
	return answer
}

func addUnansweredDelete(diags *diag.Diagnostics, kind string, answer error) {
	addLostDelete(diags, kind, "", answer)
}

func addLostDelete(diags *diag.Diagnostics, kind, tries string, answer error) {
	outcome := fmt.Sprintf("The platform didn't say whether it took the delete, so the %s may or may not be deleting", kind)
	if stopped := (resendStopped{}); errors.As(answer, &stopped) {
		attempt, id := k0rdent.RequestFailureIDs(answer)
		answer = k0rdent.WithRequestFailure(errors.New(stopped.Error()), attempt, id)
		if stopped.status == http.StatusTooManyRequests {
			outcome = "The platform turned the delete away with 429 Too Many Requests before running it, " +
				"and the read before sending it again failed, so nothing was deleted"
			if stopped.unansweredBefore || stopped.earlier != "" {
				outcome = "The platform turned the latest delete away with 429 Too Many Requests before running it, " +
					"but an earlier delete's answer was lost, so the destroy cannot say whether anything was deleted"
			}
		}
	} else if !errors.Is(answer, k0rdent.ErrTokenMint) && gatewayOrDrop(nil, answer) {
		answer = requestIncompleteError{answer}
	}
	advice := fmt.Sprintf("%s, and the %s stays in state. %s%s", outcome, kind, tries, deleteCommandAdvice)
	addAdvisedError(diags, "Could not delete the "+kind, advice, answer)
}
