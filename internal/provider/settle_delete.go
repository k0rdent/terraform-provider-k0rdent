package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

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

// deleteRequest is the DELETE a destroy sends. Its path keys the watch for
// lost answers to it.
type deleteRequest struct {
	path string
	send func(context.Context) (*http.Response, []byte, error)

	// blockersLeave reports whether everything that a refusal can be about is
	// being deleted. It's nil for an object that nothing else holds up.
	blockersLeave func(context.Context) bool
}

// deleteAttempt is one destroy starting a delete: the wait it runs under, the
// call its errors name, the object it targets, and where it reports.
type deleteAttempt[T any] struct {
	kind    stateKind[T]
	cfg     waitConfig
	what    apiCall
	target  deleteTarget[T]
	diags   *diag.Diagnostics
	started time.Time
}

func (k stateKind[T]) runDelete(cfg waitConfig, what apiCall, target deleteTarget[T], diags *diag.Diagnostics) deleteAttempt[T] {
	return deleteAttempt[T]{kind: k, cfg: cfg, what: what, target: target, diags: diags}
}

// waitsOut waits before the next delete if the last refusal clears by itself. It
// reports false if there's nothing to wait for or no time left.
func (d deleteAttempt[T]) waitsOut(ctx context.Context, request deleteRequest, conflict deleteConflict, waits int) bool {
	if conflict.response == nil {
		return false
	}
	clears := d.kind.waitsOutRefusals && refusalClears(conflict.response, conflict.body) ||
		request.blockersLeave != nil && request.blockersLeave(ctx)
	return clears && pauseRefusedDelete(ctx, d.cfg, waits, conflict.response) == nil
}

func (d deleteAttempt[T]) start(ctx context.Context, request deleteRequest) deleteStart {
	ctx = watchDeleteAnswers(ctx, request.path, d.cfg.outage())
	k, diags := d.kind, d.diags
	waits := 0
	d.started = time.Now()
	var conflict deleteConflict
	for {
		state, known, next, readErr := k.readBeforeDelete(ctx, d.target)
		switch {
		case next == deleteFailed:
			return d.reportFailedRead(ctx, readErr, conflict)
		case next != deleteReady:
			return next
		case known && state == k.deleting:
			k.logExistingDelete(ctx, state, conflict.response, conflict.body)
			return deleteAccepted
		case known && slices.Contains(k.busy, state) && (conflict.response == nil || refusedInUse(conflict.response, conflict.body)):
			if awaited, done := d.awaitDeletable(ctx, state, waits, conflict); done {
				return awaited
			}
			waits++
		case d.waitsOut(ctx, request, conflict, waits):
			waits++
		case conflict.response != nil:
			return k.reportConflict(ctx, diags, conflict.response, conflict.body, func() deleteStart {
				addAPIError(diags, d.what, conflict.response, conflict.body, nil)
				return deleteRefused
			})
		}

		resp, raw, err := request.send(d.target.withDeleteConfirmation(ctx))
		next, refused, done := d.resolveDeleteAnswer(ctx, resp, raw, err)
		if done {
			return next
		}
		conflict = refused
	}
}

// After a 409 the refusal is what the destroy reports, unless the read found another object.
type deleteConflict struct {
	response *http.Response
	body     []byte
}

func (d deleteAttempt[T]) reportFailedRead(ctx context.Context, readErr error, conflict deleteConflict) deleteStart {
	k, diags := d.kind, d.diags
	var another anotherObject
	switch {
	case errors.As(readErr, &another):
		addDeleteError(ctx, diags, "Could not read the "+k.name+" before deleting it", readErr)
	case conflict.response != nil:
		return k.reportConflict(ctx, diags, conflict.response, conflict.body, func() deleteStart {
			answer := deleteAnswerError(conflict.response, conflict.body, nil)
			if deleteLeftUnanswered(answer) {
				addUnansweredDelete(diags, k.name, answer)
				return deleteFailed
			}
			addAPIError(diags, d.what, conflict.response, conflict.body, nil)
			return deleteRefused
		})
	case ctx.Err() != nil && errors.Is(readErr, ctx.Err()) && !carriesAnswer(readErr):
		d.reportStoppedBeforeWait(ctx, true)
	default:
		reportDeleteOutcome(ctx, diags, k.name, readErr, func() {
			addDeleteError(ctx, diags, "Could not read the "+k.name+" before deleting it", readErr)
		})
	}
	return deleteFailed
}

func (d deleteAttempt[T]) resolveDeleteAnswer(ctx context.Context, resp *http.Response, raw []byte, err error,
) (next deleteStart, conflict deleteConflict, done bool) {
	k, diags := d.kind, d.diags
	var another anotherObject
	if replaced, found := replacedObject(err, k.name); found {
		err = replaced
	}
	switch {
	case errors.Is(err, errDeleteRefused):
		return deleteFailed, deleteConflict{}, true
	case errors.Is(err, errDeleteTargetGone), isNotFound(resp, raw):
		return deleteGone, deleteConflict{}, true
	case errors.Is(err, errDeleteUnderWay):
		k.logExistingDelete(ctx, k.deleting, nil, nil)
		return deleteAccepted, deleteConflict{}, true
	case errors.As(err, &another):
		another.report(ctx, diags)
		return deleteFailed, deleteConflict{}, true
	case gatewayOrDrop(resp, err), deleteLeftUnanswered(err):
		reportDeleteAnswer(ctx, diags, k.name, plainDeleteAnswer(resp, raw, err), func() {
			addUnansweredDelete(diags, k.name, deleteAnswerError(resp, raw, err))
		})
		return deleteFailed, deleteConflict{}, true
	case err != nil && ctx.Err() != nil && !carriesAnswer(err):
		reportDeleteAnswer(ctx, diags, k.name, err, func() {
			d.reportStoppedBeforeWait(ctx, false)
		})
		return deleteFailed, deleteConflict{}, true
	case err != nil:
		reportDeleteAnswer(ctx, diags, k.name, err, func() {
			addAPIError(diags, d.what, nil, nil, err)
		})
		return deleteFailed, deleteConflict{}, true
	case resp != nil && resp.StatusCode < 300:
		return deleteAccepted, deleteConflict{}, true
	case resp != nil && resp.StatusCode == http.StatusConflict:
		return deleteReady, deleteConflict{response: resp, body: raw}, false
	default:
		reportDeleteAnswer(ctx, diags, k.name, plainDeleteAnswer(resp, raw, nil), func() {
			addAPIError(diags, d.what, resp, raw, nil)
		})
		return deleteFailed, deleteConflict{}, true
	}
}

func (k stateKind[T]) readBeforeDelete(ctx context.Context, target deleteTarget[T]) (state string, known bool, next deleteStart, readErr error) {
	body, gone, err := outlasting(target.current)(ctx)
	switch {
	case gone:
		return "", false, deleteGone, nil
	case err != nil && (target.identity.uid != "" || target.same != nil):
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

func (d deleteAttempt[T]) awaitDeletable(ctx context.Context, state string, waited int, conflict deleteConflict) (next deleteStart, done bool) {
	k, cfg, diags := d.kind, d.cfg, d.diags
	tflog.Info(ctx, "the platform deletes the "+k.name+" only once its operation finishes, so the destroy waits for it",
		map[string]any{nameState: state, "waited": waited})
	paused := waited == 0
	last := state
	gone, deleting := false, false
	read := outlasting(d.target.current)
	err := waitFor(ctx, cfg, "the "+k.name+" to finish its operation before it is deleted", func(ctx context.Context) (bool, error) {
		if !paused {
			paused = true
			if err := sleepOrCancel(ctx, fullJitter(backoffCeiling(cfg, waited-1, time.Minute))); err != nil {
				return false, err
			}
		}
		body, absent, err := read(ctx)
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
		another.report(ctx, diags)
		return deleteFailed, true
	case err != nil && conflict.response != nil && !stillRunning(err):
		return k.reportConflict(ctx, diags, conflict.response, conflict.body, func() deleteStart {
			addAPIError(diags, d.what, conflict.response, conflict.body, nil)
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

func (d deleteAttempt[T]) reportStoppedBeforeWait(ctx context.Context, beforeSend bool) {
	k, started, diags := d.kind, d.started, d.diags
	err := d.cfg.stopped(ctx, "the "+k.name+" to be deleted", started)
	advice := fmt.Sprintf("The destroy stopped before the platform answered it, so the %s may or may not "+
		"be deleting, and it stays in state.", k.name)
	if beforeSend {
		advice = fmt.Sprintf("The destroy stopped while checking its target. This destroy sent no delete, "+
			"and the %s stays in state.", k.name)
	}
	advice += " " + deleteCommandAdvice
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
		"timeout. Nor does it work while the platform deletes a %s that never finished creating: that apply is "+
		"refused, so run `terraform destroy` again instead.", what, kind, kind)
}

func taintedDeleteRetry(kind string) string {
	return fmt.Sprintf(" For a tainted %s, run the same command again, using a fresh plan if you applied a saved plan.", kind)
}

func refusedInUse(resp *http.Response, body []byte) bool {
	var refusal *k0rdent.APIError
	return errors.As(k0rdent.CheckResponse(resp, body), &refusal) && refusal.HasReason(conflictInUse)
}

// refusalClears reports whether a settled object's delete was refused for
// something that ends by itself. API v1.3 sends a Retry-After while the
// object's credentials change. Later versions name every such cause
// CONFLICT_STATE. CONFLICT_IN_USE alone can last for as long as another
// object uses this one.
func refusalClears(resp *http.Response, body []byte) bool {
	var refusal *k0rdent.APIError
	if !errors.As(k0rdent.CheckResponse(resp, body), &refusal) {
		return false
	}
	_, timed := retryAfter(resp.Header, time.Now())
	return refusal.HasReason(conflictState) || timed && refusal.HasReason(conflictInUse)
}

func pauseRefusedDelete(ctx context.Context, cfg waitConfig, waited int, resp *http.Response) error {
	after, _ := retryAfter(resp.Header, time.Now())
	return sleepOrCancel(ctx, max(after, fullJitter(backoffCeiling(cfg, waited, time.Minute))))
}

func (k stateKind[T]) destroyTarget(ctx context.Context, cfg waitConfig, request deleteRequest, target deleteTarget[T], diags *diag.Diagnostics) deleteStart {
	ctx = watchDeleteAnswers(ctx, request.path, cfg.outage())
	started := k.runDelete(cfg, apiCall("delete the "+k.name), target, diags).start(ctx, request)
	if started != deleteAccepted {
		return started
	}
	err := k.awaitDeleteCurrent(ctx, cfg, "the "+k.name+" to finish deleting", target.current)
	var another anotherObject
	if err == nil || errors.As(err, &another) {
		k.reportDeleteWait(ctx, diags, err)
		return started
	}
	reportDeleteOutcome(ctx, diags, k.name, err, func() { k.reportDeleteWait(ctx, diags, err) })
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

func (k stateKind[T]) reportDeleteWait(ctx context.Context, diags *diag.Diagnostics, err error) {
	if err == nil {
		return
	}
	summary := "The " + k.name + " did not finish deleting"
	var another anotherObject
	if errors.As(err, &another) {
		another.afterDelete = true
		another.report(ctx, diags)
		return
	}
	addDeleteWaitError(diags, k.name, ResourceName(k.resource), summary, err)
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

// awaitNameFree waits until an object that a create found being deleted is gone,
// or isn't being deleted any more. The create then reads its name again.
func (k stateKind[T]) awaitNameFree(ctx context.Context, cfg waitConfig, read stateRead[T]) error {
	cfg.Timeout = k.timeout(cfg)
	last := ""
	err := waitFor(ctx, cfg, "the "+k.name+" to finish deleting before create", func(ctx context.Context) (bool, error) {
		body, gone, err := readWhileDeleting(ctx, read)
		if gone || err != nil {
			return gone, err
		}
		last, _ = k.state(*body)
		return !goingAway(last), nil
	})
	return withLastState(err, last)
}
