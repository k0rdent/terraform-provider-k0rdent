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
