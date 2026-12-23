package provider

import (
	"fmt"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type answerError struct {
	status, requestID, says string
	attempt                 k0rdent.RequestAttempt
}

func (e *answerError) Error() string { return "the platform answered " + e.status + e.says }

func newAnswerError(resp *http.Response, says string) error {
	if resp == nil {
		return &answerError{status: "no response", says: says}
	}
	return &answerError{status: resp.Status, requestID: k0rdent.RequestIDFromHeader(resp.Header),
		attempt: k0rdent.RequestAttemptFrom(resp.Request), says: says}
}

func answeredWithout(resp *http.Response, what string) error {
	return newAnswerError(resp, " with no "+what)
}

type capacityWaitError struct {
	error
	advice, requestID string
	attempt           k0rdent.RequestAttempt
}

func (e capacityWaitError) Unwrap() error { return e.error }

func withCapacityRecovery(err error, resource, reason string, resp *http.Response) error {
	if reason != string(k0rdent.StateReasonINSUFFICIENTCAPACITY) {
		return err
	}
	advice := "Choose a smaller size if the configuration supports it, or apply again later. You can also use a project in another region."
	switch resource {
	case subnetResourceSuffix:
		advice = "Ask for a smaller address block with a larger `prefix_length`, or choose another `address_pool` with space."
	case networkResourceSuffix:
		advice = "Wait for capacity and apply again later, or use a project in another region."
	}
	metadata := k0rdent.NewAPIError(resp, nil)
	return capacityWaitError{error: err, advice: advice, requestID: metadata.RequestID, attempt: metadata.Attempt}
}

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

func statusOf(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func responseError(resp *http.Response, body []byte) error {
	if err := k0rdent.CheckResponse(resp, body); err != nil {
		return err
	}
	return newAnswerError(resp, ", which this provider does not know how to read")
}
