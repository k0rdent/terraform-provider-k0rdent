package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// A refusal returned with a nil error is waited out. A provisionalFailure keeps polling within its provisional window, while other errors end the wait.
type admitJudge func(ctx context.Context, resp *http.Response, body []byte) (admitted bool, refusal *k0rdent.APIError, err error)

// A scale request never inherits permission to edit failed metadata.
type admissionKey struct{}

var errAdmissionBusy = errors.New("the operation is still in progress")

func awaitAdmitted(ctx context.Context, cfg waitConfig, what string,
	send func(context.Context) (*http.Response, []byte, error), judge admitJudge,
) error {
	ctx = context.WithValue(ctx, admissionKey{}, true)
	var last *k0rdent.APIError
	inFlight := false
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		resp, body, err := send(ctx)
		// The live owner is busy. Poll the gate under the existing
		// deadline. A failed identity check always ends admission.
		if errors.Is(err, errAdmissionBusy) {
			inFlight = false
			return false, nil
		}
		var refused sendRefused
		inFlight = err != nil && ctx.Err() != nil && !errors.As(err, &refused)
		if err != nil {
			return false, err
		}
		admitted, refusal, err := judge(ctx, resp, body)
		if refusal != nil {
			last = refusal
		}
		return admitted, err
	})
	switch {
	case err == nil:
		return nil
	case inFlight && stillRunning(err):
		return writeInFlight{err}
	case last != nil && stillRunning(err) && !waitInterrupted(err):
		return refusedUntilTimeout{last}
	}
	return err
}

type refusedUntilTimeout struct{ *k0rdent.APIError }

func (e refusedUntilTimeout) Unwrap() error { return e.APIError }

type writeInFlight struct{ err error }

func (e writeInFlight) Error() string { return e.err.Error() }
func (e writeInFlight) Unwrap() error { return e.err }

type sendRefused struct{ err error }

func (e sendRefused) Error() string { return e.err.Error() }
func (e sendRefused) Unwrap() error { return e.err }

func isRefusedUntilTimeout(err error) bool {
	var refused refusedUntilTimeout
	return errors.As(err, &refused)
}

func isWriteInFlight(err error) bool {
	var cut writeInFlight
	return errors.As(err, &cut)
}
