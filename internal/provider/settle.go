package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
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

func (k stateKind[T]) awaitSettled(ctx context.Context, cfg waitConfig, what string, read stateRead[T]) error {
	var last string
	var failing error
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		body, resp, raw, err := read(ctx)
		if err != nil {
			return false, err
		}
		if body == nil {
			return false, fmt.Errorf("reading the %s while waiting: %w", k.name,
				k0rdent.CheckResponse(resp, raw))
		}
		last, _ = k.state(*body)
		result, failure := k.decide(k.settle, *body)
		if failure != nil && last == failedState && k.reason != nil {
			failure = withCapacityRecovery(failure, k.resource, k.reason(*body), resp)
		}
		done, err := probeVerdict(result, failure)
		failing, err = k.provisionalEvidence(*body, resp, err)
		return done, err
	})
	return withFailure(withLastState(err, last), failing)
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

func (k stateKind[T]) awaitDeleted(ctx context.Context, cfg waitConfig, what string, read stateRead[T]) error {
	return k.awaitDeleteCurrent(ctx, cfg, what, func(ctx context.Context) (*T, bool, error) {
		return readWhileDeleting(ctx, read)
	})
}

func (k stateKind[T]) awaitDeleteCurrent(ctx context.Context, cfg waitConfig, what string,
	read func(context.Context) (*T, bool, error)) error {
	var last string
	err := waitFor(ctx, cfg, what, func(ctx context.Context) (bool, error) {
		body, gone, err := read(ctx)
		if body == nil {
			return gone, err
		}
		last, _ = k.state(*body)
		return probeVerdict(k.decide(k.delete, *body))
	})
	return withLastState(err, last)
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

func (k stateKind[T]) startDelete(ctx context.Context, cfg waitConfig, targetPath string, what apiCall, send func(context.Context) (*http.Response, []byte, error), target deleteTarget[T], diags *diag.Diagnostics) deleteStart {
	ctx = watchDeleteAnswers(ctx, targetPath)
	waits := 0
	started := time.Now()
	var conflict *http.Response
	var conflictBody []byte
	for {
		state, known, next, readErr := k.readBeforeDelete(ctx, target)
		switch {
		case next == deleteFailed:
			return k.reportFailedRead(ctx, diags, what, readErr, conflict, conflictBody)
		case next != deleteReady:
			return next
		case known && state == k.deleting:
			k.logExistingDelete(ctx, state, conflict, conflictBody)
			return deleteAccepted
		case known && slices.Contains(k.busy, state) && (conflict == nil || refusedInUse(conflict, conflictBody)):
			refusal := retainedDeleteRefusal{action: what, response: conflict, body: conflictBody}
			if awaited, done := k.awaitDeletable(ctx, cfg, state, waits, target, diags, refusal); done {
				return awaited
			}
			waits++
		case conflict != nil:
			return k.reportConflict(ctx, diags, conflict, conflictBody, func() deleteStart {
				addAPIError(diags, what, conflict, conflictBody, nil)
				return deleteRefused
			})
		}

		resp, raw, err := send(target.withDeleteConfirmation(ctx))
		next, refused, body, done := k.resolveDeleteAnswer(ctx, what, resp, raw, err, diags, func() {
			k.reportStoppedBeforeWait(ctx, cfg, started, diags)
		})
		if done {
			return next
		}
		conflict, conflictBody = refused, body
	}
}

// After a 409 the refusal is what the destroy reports, unless the read found another object.
func (k stateKind[T]) reportFailedRead(ctx context.Context, diags *diag.Diagnostics, what apiCall, readErr error,
	conflict *http.Response, conflictBody []byte,
) deleteStart {
	var another anotherObject
	switch {
	case errors.As(readErr, &another):
		addDeleteError(diags, "Could not read the "+k.name+" before deleting it", readErr)
	case conflict != nil:
		return k.reportConflict(ctx, diags, conflict, conflictBody, func() deleteStart {
			answer := deleteAnswerError(conflict, conflictBody, nil)
			if deleteLeftUnanswered(answer) {
				addUnansweredDelete(diags, k.name, answer)
				return deleteFailed
			}
			addAPIError(diags, what, conflict, conflictBody, nil)
			return deleteRefused
		})
	default:
		reportDeleteOutcome(ctx, diags, k.name, readErr, func() {
			addDeleteError(diags, "Could not read the "+k.name+" before deleting it", readErr)
		})
	}
	return deleteFailed
}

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

func (k stateKind[T]) readBeforeDelete(ctx context.Context, target deleteTarget[T]) (state string, known bool, next deleteStart, readErr error) {
	body, gone, err := target.current(ctx)
	switch {
	case gone:
		return "", false, deleteGone, nil
	case err != nil && target.identity.uid != "":
		return "", false, deleteFailed, err
	}
	state, known = k.stateOf(body)
	return state, known, deleteReady, nil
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

func (k stateKind[T]) awaitDeletable(ctx context.Context, cfg waitConfig, state string, waited int, target deleteTarget[T],
	diags *diag.Diagnostics, refusal retainedDeleteRefusal,
) (next deleteStart, done bool) {
	tflog.Info(ctx, "the platform deletes the "+k.name+" only once its operation finishes, so the destroy waits for it",
		map[string]any{nameState: state, "waited": waited})
	paused := waited == 0
	last := state
	gone, deleting := false, false
	err := waitFor(ctx, cfg, "the "+k.name+" to finish its operation before it is deleted", func(ctx context.Context) (bool, error) {
		if !paused {
			paused = true
			if err := sleepOrCancel(ctx, fullJitter(backoffCeiling(cfg, waited-1, time.Minute))); err != nil {
				return false, err
			}
		}
		body, absent, err := target.current(ctx)
		if body == nil {
			gone = absent
			return absent, err
		}
		now, _ := k.state(*body)
		last = now
		deleting = now == k.deleting
		return !slices.Contains(k.busy, now), nil
	})
	var another anotherObject
	switch {
	case errors.As(err, &another):
		another.report(diags)
		return deleteFailed, true
	case err != nil && refusal.response != nil && !stillRunning(err):
		return k.reportConflict(ctx, diags, refusal.response, refusal.body, func() deleteStart {
			addAPIError(diags, refusal.action, refusal.response, refusal.body, nil)
			return deleteRefused
		}), true
	case err != nil:
		reportDeleteOutcome(ctx, diags, k.name, withLastState(err, last), func() {
			k.reportBusyWait(diags, withLastState(err, last))
		})
		return deleteFailed, true
	case gone:
		return deleteGone, true
	case deleting:
		return deleteAccepted, true
	}
	return 0, false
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

func (k stateKind[T]) destroy(ctx context.Context, cfg waitConfig, targetPath string, send func(context.Context) (*http.Response, []byte, error), read stateRead[T], identity deleteIdentity, diags *diag.Diagnostics) deleteStart {
	ctx = watchDeleteAnswers(ctx, targetPath)
	target := k.deleteTarget(identity, read)
	started := k.startDelete(ctx, cfg, targetPath, apiCall("delete the "+k.name), send, target, diags)
	if started != deleteAccepted {
		return started
	}
	err := k.awaitDeleteCurrent(ctx, cfg, "the "+k.name+" to finish deleting", target.current)
	var another anotherObject
	if err == nil || errors.As(err, &another) {
		k.reportDeleteWait(diags, err)
		return started
	}
	reportDeleteOutcome(ctx, diags, k.name, err, func() { k.reportDeleteWait(diags, err) })
	return started
}

// After a lost answer, a 409 refusal isn't a plain refusal.
func (k stateKind[T]) reportConflict(ctx context.Context, diags *diag.Diagnostics, conflict *http.Response,
	body []byte, report func() deleteStart,
) deleteStart {
	next := deleteFailed
	if !reportDeleteOutcome(ctx, diags, k.name, k0rdent.CheckResponse(conflict, body), func() { next = report() }) {
		return next
	}
	return deleteFailed
}

func (k stateKind[T]) deleteTarget(identity deleteIdentity, read stateRead[T]) deleteTarget[T] {
	return deleteTarget[T]{kind: k.name, identity: identity, read: read, uid: k.uid,
		deleting: func(body T) bool {
			state, known := k.state(body)
			return known && state == k.deleting
		}}
}

func (k stateKind[T]) reportDeleteWait(diags *diag.Diagnostics, err error) {
	if err == nil {
		return
	}
	summary := "The " + k.name + " did not finish deleting"
	var another anotherObject
	if errors.As(err, &another) {
		another.afterDelete = true
		another.report(diags)
		return
	}
	addDeleteWaitError(diags, k.name, ResourceName(k.resource), summary, err)
}

func (k stateKind[T]) stateOf(body *T) (string, bool) {
	if body == nil {
		return "", false
	}
	return k.state(*body)
}

func probeVerdict(v verdict, err error) (bool, error) {
	switch v {
	case settled:
		return true, nil
	case keepWaiting:
		return false, nil
	case failsProvisionally:
		return false, provisionalFailure{err: err}
	default:
		return false, err
	}
}

func stateDetail(message *string, reason string) string {
	var parts []string
	if reason != "" {
		parts = append(parts, "reason "+reason)
	}
	if message != nil && *message != "" {
		parts = append(parts, *message)
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, "; ")
}

func reasonString(r *k0rdent.StateReason) string {
	if r == nil {
		return ""
	}
	return string(*r)
}

func goingAway(state string) bool {
	return state == stateDeleting || state == "deleted"
}

const deleteRefusedAdvice = "The platform ended this delete without deleting it"

func addDeleteWaitError(diags *diag.Diagnostics, kind, resourceName, summary string, err error) {
	if refusedByPlatform(err) && !stillRunning(err) {
		addAdvisedError(diags, summary, fmt.Sprintf(deleteRefusedAdvice+", and the %s stays "+
			"in state. Next: run `terraform destroy` again, which asks the platform to delete it again.\n\n"+
			"If that fails the same way, the platform can't finish deleting it. Pass the details above to "+
			"whoever runs the landscape. ", kind)+removedBlockAdvice(kind, resourceName), err)
		return
	}
	if !stillRunning(err) {
		addWaitError(diags, summary, err)
		return
	}
	advice := fmt.Sprintf("The %s stays in state while the platform carries on deleting it. "+
		"Next: run `terraform destroy` again. It reads the %s first and waits for this same delete "+
		"rather than sending another.", kind, kind)
	if !waitInterrupted(err) {
		advice += raiseDeleteTimeoutAdvice("a delete", kind) + taintedDeleteRetry(kind)
	}
	addAdvisedError(diags, summary, advice, err)
}

func removedBlockAdvice(kind, resourceName string) string {
	return fmt.Sprintf("To stop managing the %s until then, without editing state by hand, delete its "+
		"block from the configuration and add this one, %s:\n\n"+
		"    removed {\n"+
		"      from = <address>\n"+
		"      lifecycle {\n"+
		"        destroy = false\n"+
		"      }\n"+
		"    }\n\n"+
		"Then `terraform apply`. Terraform forgets the %s and leaves it on the platform, and the plan "+
		"shows that before anything happens. This needs Terraform 1.7 or later.", kind, addressHint(resourceName), kind)
}

func addressHint(resourceName string) string {
	return "replacing <address> with this resource's address, such as " + resourceName + ".example"
}
