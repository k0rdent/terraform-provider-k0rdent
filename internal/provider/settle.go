package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

type verdict int

const (
	// The zero value, so a state a table leaves out stops the wait.
	unrecognised verdict = iota
	keepWaiting
	settled
	settledOnceReady
	failsProvisionally
	failsTerminally
)

const (
	reportsAs   = "the platform reports %s as %s"
	afterDelete = "the platform reports %s as %q after the delete was accepted"
	failedState = "failed"
)

type stateRule struct {
	verdict verdict
	says    string
	detail  bool
}

type stateTable struct {
	missing stateRule
	states  map[string]stateRule
}

type stateKind[T any] struct {
	name        string
	subject     string
	state       func(T) (string, bool)
	detail      func(T) string
	uid         func(T) string
	reason      func(T) string
	ready       func(T) (bool, error)
	final       func(T) bool
	failedSince func(T) time.Time

	settle stateTable
	delete stateTable

	deleting string

	busy []string

	released []string

	resource string
	long     bool
}

func (k stateKind[T]) timeout(cfg waitConfig) time.Duration {
	if k.long {
		return cfg.long()
	}
	return cfg.Timeout
}

type stateRead[T any] func(context.Context) (body *T, resp *http.Response, raw []byte, err error)

func (k stateKind[T]) decide(table stateTable, body T) (verdict, error) {
	state, reported := k.state(body)
	rule := table.missing
	if reported {
		rule = table.states[state]
	}

	switch rule.verdict {
	case settled, keepWaiting:
		return rule.verdict, nil
	case settledOnceReady:
		ready, err := k.ready(body)
		switch {
		case err != nil:
			return failsTerminally, err
		case ready:
			return settled, nil
		default:
			return keepWaiting, nil
		}
	case failsProvisionally, failsTerminally:
		v := rule.verdict
		if v == failsProvisionally && k.final != nil && k.final(body) {
			v = failsTerminally
		}
		subject := k.subject
		if subject == "" {
			subject = "the " + k.name
		}
		says := rule.says
		if says == "" {
			says = reportsAs
		}
		msg := fmt.Sprintf(says, subject, state)
		if rule.detail && k.detail != nil {
			msg += k.detail(body)
		}
		return v, platformRefusal{msg}
	default:
		return unrecognised, unknownStateError(k.name, state)
	}
}

type platformRefusal struct{ msg string }

func (p platformRefusal) Error() string { return p.msg }

func refusedByPlatform(err error) bool {
	var r platformRefusal
	return errors.As(err, &r)
}

func (k stateKind[T]) provisionalEvidence(body T, resp *http.Response, err error) (error, error) {
	var provisional provisionalFailure
	if !errors.As(err, &provisional) {
		return nil, err
	}
	if k.failedSince == nil {
		return provisional.err, err
	}
	provisional.since = failedAtLocally(k.failedSince(body), resp)
	return provisional.err, provisional
}

// Aged by the answer's own Date header, so clock skew can't shorten the window.
func failedAtLocally(completed time.Time, resp *http.Response) time.Time {
	if completed.IsZero() || resp == nil {
		return time.Time{}
	}
	date, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil {
		return time.Time{}
	}
	return time.Now().Add(completed.Sub(date))
}

func readWhileDeleting[T any](ctx context.Context, read stateRead[T]) (*T, bool, error) {
	body, resp, raw, err := read(ctx)
	switch {
	case err != nil:
		return nil, false, err
	case isNotFound(resp, raw):
		return nil, true, nil
	case body == nil:
		return nil, false, k0rdent.CheckResponse(resp, raw)
	default:
		return body, false, nil
	}
}

type deleteTarget[T any] struct {
	kind     string
	identity deleteIdentity
	read     stateRead[T]
	uid      func(T) string
	same     func(T) error
	deleting func(T) bool
}

var (
	errDeleteTargetGone = errors.New("the object is already gone")
	errDeleteUnderWay   = errors.New("the object is already being deleted")
)

func (d deleteTarget[T]) current(ctx context.Context) (*T, bool, error) {
	body, gone, err := readWhileDeleting(ctx, d.read)
	if gone || err != nil {
		return body, gone, err
	}
	if d.identity.uid != "" {
		if body == nil {
			return nil, false, d.identity.check(d.kind, "")
		}
		if d.uid != nil {
			if err := d.identity.check(d.kind, d.uid(*body)); err != nil {
				return nil, false, err
			}
		}
	}
	if body != nil && d.same != nil {
		if err := d.same(*body); err != nil {
			return nil, false, err
		}
	}
	return body, false, nil
}

func (d deleteTarget[T]) verify(ctx context.Context) error {
	if d.identity.uid == "" && d.same == nil {
		return nil
	}
	_, gone, err := d.current(ctx)
	if gone {
		return errDeleteTargetGone
	}
	return err
}

func (d deleteTarget[T]) confirmDelete(ctx context.Context) error {
	live, gone, err := d.current(ctx)
	switch {
	case gone:
		return errDeleteTargetGone
	case err != nil:
		return err
	case d.deleting != nil && live != nil && d.deleting(*live):
		return errDeleteUnderWay
	}
	return nil
}

func (d deleteTarget[T]) withConfirmation(ctx context.Context) context.Context {
	if d.identity.uid == "" && d.same == nil {
		return ctx
	}
	return confirmBeforeResend(ctx, d.verify)
}

func (d deleteTarget[T]) withDeleteConfirmation(ctx context.Context) context.Context {
	if d.identity.uid == "" && d.same == nil {
		return ctx
	}
	return confirmBeforeAnyResend(ctx, d.confirmDelete)
}

func (d deleteTarget[T]) checkThenDelete(ctx context.Context, send func(context.Context) (*http.Response, []byte, error)) (*http.Response, []byte, error) {
	if err := d.verify(ctx); err != nil {
		return nil, nil, err
	}
	return send(d.withDeleteConfirmation(ctx))
}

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
	return reportLostDelete(ctx, diags, kind, outcome, false, report)
}

func reportDeleteAnswer(ctx context.Context, diags *diag.Diagnostics, kind string, answer error, report func()) bool {
	return reportLostDelete(ctx, diags, kind, answer, true, report)
}

func reportLostDelete(ctx context.Context, diags *diag.Diagnostics, kind string, outcome error, isAnswer bool, report func()) bool {
	earlier, lost := lostDeleteAnswers(ctx, isAnswer)
	if !lost {
		report()
		return false
	}
	var stopped resendStopped
	switch {
	case errors.As(outcome, &stopped):
		stopped.earlier = strings.Join(earlier, ", ")
		outcome = stopped
	case len(earlier) > 0:
		requestID := requestIDIn(outcome)
		if gatewayOrDrop(nil, outcome) {
			outcome = requestIncompleteError{outcome}
		}
		outcome = unansweredDelete{fmt.Errorf("%v; earlier attempts had unknown outcomes: %s%s",
			withoutInlineRequestID(outcome), strings.Join(earlier, ", "), requestIDLine(requestID))}
	}
	addUnansweredDelete(diags, kind, outcome)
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
	outcome := fmt.Sprintf("The platform didn't say whether it took the delete, so the %s may or may not be deleting", kind)
	if stopped := (resendStopped{}); errors.As(answer, &stopped) {
		answer = errors.New(stopped.Error())
		if stopped.status == http.StatusTooManyRequests {
			outcome = "The platform turned the delete away with 429 Too Many Requests before running it, " +
				"and the read before sending it again failed, so nothing was deleted"
			if stopped.earlier != "" {
				outcome = "The platform turned the latest delete away with 429 Too Many Requests before running it, " +
					"but an earlier delete's answer was lost, so the destroy cannot say whether anything was deleted"
			}
		}
	} else if !errors.Is(answer, k0rdent.ErrTokenMint) && gatewayOrDrop(nil, answer) {
		answer = requestIncompleteError{answer}
	}
	advice := fmt.Sprintf("%s, and the %s stays in state. %s", outcome, kind, deleteCommandAdvice)
	addAdvisedError(diags, "Could not delete the "+kind, advice, answer)
}

type deleteStart int

const (
	deleteFailed deleteStart = iota
	deleteRefused
	deleteGone
	deleteAccepted
	deleteReady
)

// The check that refused has already reported why.
var errDeleteRefused = errors.New("the delete was refused before it was sent")

func (k stateKind[T]) resolveDeleteAnswer(ctx context.Context, what apiCall,
	resp *http.Response, raw []byte, err error, diags *diag.Diagnostics, stoppedBeforeWait func(),
) (next deleteStart, conflict *http.Response, conflictBody []byte, done bool) {
	var another anotherObject
	switch {
	case errors.Is(err, errDeleteRefused):
		return deleteFailed, nil, nil, true
	case errors.Is(err, errDeleteTargetGone), isNotFound(resp, raw):
		return deleteGone, nil, nil, true
	case errors.Is(err, errDeleteUnderWay):
		k.logExistingDelete(ctx, k.deleting, nil, nil)
		return deleteAccepted, nil, nil, true
	case errors.As(err, &another):
		another.report(diags)
		return deleteFailed, nil, nil, true
	case gatewayOrDrop(resp, err), deleteLeftUnanswered(err):
		reportDeleteAnswer(ctx, diags, k.name, plainDeleteAnswer(resp, raw, err), func() {
			addUnansweredDelete(diags, k.name, deleteAnswerError(resp, raw, err))
		})
		return deleteFailed, nil, nil, true
	case err != nil && ctx.Err() != nil && !carriesAnswer(err):
		reportDeleteAnswer(ctx, diags, k.name, err, stoppedBeforeWait)
		return deleteFailed, nil, nil, true
	case err != nil:
		reportDeleteAnswer(ctx, diags, k.name, err, func() {
			addAPIError(diags, what, nil, nil, err)
		})
		return deleteFailed, nil, nil, true
	case resp != nil && resp.StatusCode < 300:
		return deleteAccepted, nil, nil, true
	case resp != nil && resp.StatusCode == http.StatusConflict:
		return deleteReady, resp, raw, false
	default:
		reportDeleteAnswer(ctx, diags, k.name, plainDeleteAnswer(resp, raw, nil), func() {
			addAPIError(diags, what, resp, raw, nil)
		})
		return deleteFailed, nil, nil, true
	}
}

func (k stateKind[T]) logExistingDelete(ctx context.Context, state string, conflict *http.Response, raw []byte) {
	if conflict == nil {
		tflog.Info(ctx, "the "+k.name+" is already being deleted, so that delete is waited out rather than sent again",
			map[string]any{nameState: state})
		return
	}
	tflog.Info(ctx, "the delete was refused because the "+k.name+" is already being deleted, so it's waited out",
		withRequestID(map[string]any{nameState: state}, conflict, raw))
}

type retainedDeleteRefusal struct {
	action   apiCall
	response *http.Response
	body     []byte
}

func (k stateKind[T]) reportBusyWait(diags *diag.Diagnostics, err error) {
	summary := "The " + k.name + "'s operation did not finish before the destroy stopped waiting"
	if !stillRunning(err) {
		addWaitError(diags, summary, err)
		return
	}
	advice := fmt.Sprintf("The platform doesn't delete the %s while it's %s, so the destroy waited for "+
		"the operation running on it to finish, and the wait ended first. Nothing was deleted, "+
		"and the %s stays in state. Next: run `terraform destroy` again, which waits for the same operation "+
		"and then deletes the %s.", k.name, orList(k.busy), k.name, k.name)
	if !waitInterrupted(err) {
		advice += raiseDeleteTimeoutAdvice("the operation", k.name) + taintedDeleteRetry(k.name)
	}
	addAdvisedError(diags, summary, advice, err)
}

func (k stateKind[T]) reportStoppedBeforeWait(ctx context.Context, cfg waitConfig, started time.Time, diags *diag.Diagnostics) {
	raise := cfg.Raise
	if raise == "" {
		raise = "the resource's `timeouts` block, or `operation_timeout` in the provider block"
	}
	err := stoppedWaiting{
		what: "the " + k.name + " to be deleted", waited: time.Since(started), raise: raise,
		interrupted: !errors.Is(ctx.Err(), context.DeadlineExceeded),
	}
	advice := fmt.Sprintf("The destroy stopped before the platform answered it, so the %s may or may not "+
		"be deleting, and it stays in state. %s", k.name, deleteCommandAdvice)
	if !err.interrupted {
		advice += raiseDeleteTimeoutAdvice("a delete", k.name)
	}
	addAdvisedError(diags, "The "+k.name+" did not finish deleting", advice, err)
}

func carriesAnswer(err error) bool {
	var answered *k0rdent.APIError
	return errors.As(err, &answered)
}

func raiseDeleteTimeoutAdvice(what, kind string) string {
	return fmt.Sprintf(" If %s routinely takes this long, raise `delete` in the resource's `timeouts` "+
		"block and apply before destroying, since a destroy reads its timeout from state. That doesn't work "+
		"for a tainted %s: apply replaces it, and the destroy half of that replacement still reads the old "+
		"timeout.", what, kind)
}

func taintedDeleteRetry(kind string) string {
	return fmt.Sprintf(" For a tainted %s, run the same command again, using a fresh plan if you applied a saved plan.", kind)
}

func refusedInUse(resp *http.Response, body []byte) bool {
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(resp, body), &refusal) && refusal.HasReason(conflictInUse)
}
