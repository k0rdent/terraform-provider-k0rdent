package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
)

func (t rateLimitTransport) confirmUnansweredDelete(ctx context.Context, resp *http.Response, unanswered bool) (bool, error) {
	if !unanswered {
		return false, nil
	}
	confirm, ok := ctx.Value(confirmUnansweredDeleteKey{}).(func(context.Context) error)
	if !ok || confirm == nil {
		return false, nil
	}
	ctx = deleteConfirmationReadContext(ctx)
	err := confirm(ctx)
	if !errors.Is(err, errDeleteTargetGone) && !errors.Is(err, errDeleteUnderWay) {
		return false, nil
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	return true, err
}

type resendStopped struct {
	answered, method, path string
	status                 int
	unansweredBefore       bool
	err                    error
	earlier                string
}

func (e resendStopped) Error() string {
	msg := fmt.Sprintf("%s %s %s, and the read before sending it again stopped it: %v", e.answered, e.method, e.path, e.err)
	if e.earlier != "" {
		msg += "; earlier attempts had unknown outcomes: " + e.earlier
	}
	return msg
}

func (e resendStopped) Unwrap() error { return e.err }

func confirmResend(ctx context.Context, req *http.Request, confirm func(context.Context) error, status int, answered string) error {
	if confirm == nil {
		return nil
	}
	history, ok := ctx.Value(resendUnansweredKey{}).(*resendHistory)
	ctx = deleteConfirmationReadContext(ctx)
	if err := confirm(ctx); err != nil {
		return resendStopped{answered: answered, method: req.Method, path: req.URL.EscapedPath(), status: status,
			unansweredBefore: ok && history != nil && history.unanswered, err: err}
	}
	return nil
}

func resendConfirmation(ctx context.Context, req *http.Request, operation string) func(context.Context) error {
	confirm, held := ctx.Value(confirmKey{}).(func(context.Context) error)
	// Confirming a deferred mint would wait on the same token.
	if !held || operation == mintTokenOperation || req.Method == http.MethodGet || req.Method == http.MethodHead {
		return nil
	}
	return confirm
}

func (t rateLimitTransport) requestForResend(req *http.Request) (*http.Request, error) {
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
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

func (t rateLimitTransport) mayResend(req *http.Request, attempt int) bool {
	return attempt < t.retries && (req.Body == nil || req.GetBody != nil)
}

type confirmKey struct{}

func confirmBeforeResend(ctx context.Context, confirm func(context.Context) error) context.Context {
	return context.WithValue(ctx, confirmKey{}, confirm)
}

type resendUnansweredKey struct{}

var (
	errDeleteTargetGone = errors.New("the object is already gone")
	errDeleteUnderWay   = errors.New("the object is already being deleted")
)

type confirmUnansweredDeleteKey struct{}

type resendHistory struct{ unanswered bool }

func confirmBeforeAnyResend(ctx context.Context, confirm func(context.Context) error) context.Context {
	ctx = context.WithValue(confirmBeforeResend(ctx, confirm), resendUnansweredKey{}, &resendHistory{})
	return context.WithValue(ctx, confirmUnansweredDeleteKey{}, confirm)
}

func deleteConfirmationReadContext(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, confirmKey{}, nil)
	ctx = context.WithValue(ctx, confirmUnansweredDeleteKey{}, nil)
	return context.WithValue(ctx, resendUnansweredKey{}, nil)
}

func confirmHeldWrite(ctx context.Context) error {
	if confirm, ok := ctx.Value(confirmKey{}).(func(context.Context) error); ok {
		return confirm(deleteConfirmationReadContext(ctx))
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

type securityGroupTakeoverRulesKey struct{}

// verifyResend checks the write right before sending. The caller has already
// checked ownership for the first attempt.
func verifyResend(ctx context.Context, attempt int, method, operation string) error {
	if attempt > 0 && needsWriteCheck(ctx, method, operation) {
		if err := ownershipGate(ctx); err != nil {
			return err
		}
	}
	if check, held := ctx.Value(securityGroupTakeoverRulesKey{}).(writePermit); held && method == http.MethodPatch {
		return check(ctx)
	}
	return nil
}

func needsWriteCheck(ctx context.Context, method, op string) bool {
	return method != http.MethodGet && method != http.MethodHead && op != mintTokenOperation && ctx.Value(permitKey{}) != nil
}
