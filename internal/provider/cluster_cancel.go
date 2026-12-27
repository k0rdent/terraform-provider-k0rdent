package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"syscall"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const opDeleteCluster = "delete the cluster"

// Nothing is undone on a failed wait, so the operation keeps running. Only a
// destroy and the cancel action cancel it. A create whose wait stops is
// resume.go's to report.
var (
	changeKeepsRunning = "The change is still running on the platform, and the provider does not " +
		"cancel it on a failed wait. The next plan reads where it got to. `terraform destroy` cancels " +
		"it and removes the cluster, unless `on_destroy_busy` is `wait`, when it waits for the change " +
		"to finish first. The `" + ResourceName(clusterCancelOperationActionSuffix) +
		"` action cancels it and keeps the cluster, which the platform then settles `failed`, or, from API " +
		"v1.3.1, `active` with its old node counts after a scale it stopped before it changed the cluster."
)

// A wait that stopped on `failed` isn't on a running change, so the plan's
// warning for a `failed` cluster gives the ways out instead.
func addClusterWaitError(diags *diag.Diagnostics, summary, advice string, err error) {
	if failedWhenStopped(err) {
		addAdvisedError(diags, summary, "Nothing was deleted. While the cluster is still `failed`, "+
			"`terraform plan` warns with the platform's reason and the ways to recover it.", err)
		return
	}
	if errors.Is(err, errWaitTimeout) {
		addAdvisedError(diags, summary, advice, err)
		return
	}
	addWaitError(diags, summary, err)
}

// warnOnBusyDestroy says before the approval what the destroy will do with the
// operation the cluster is running, since whatever it was doing won't finish.
// It reads state as of the last refresh, so an operation started since is only
// reported by the apply. A tainted cluster being replaced can't be seen either:
// Terraform plans that with a null prior state, so it looks like a create, and
// createGuard names the cancel.
func warnOnBusyDestroy(ctx context.Context, st tfsdk.State, record createRecord, diags *diag.Diagnostics) {
	var prior, id, onBusy, onCreate types.String
	// Not worth failing a plan over: a state that can't be read warns nobody.
	if st.GetAttribute(ctx, path.Root(nameState), &prior).HasError() ||
		st.GetAttribute(ctx, path.Root("id"), &id).HasError() ||
		st.GetAttribute(ctx, path.Root(onDestroyBusyAttribute), &onBusy).HasError() ||
		st.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreate).HasError() {
		return
	}
	from := k0rdent.ClusterState(prior.ValueString())
	if !cancellable(from) {
		return
	}
	if destroyBusyOf(onBusy) == destroyWaits {
		// Local: decided from prior state, no request made.
		diags.AddWarning(redactDiagnosticText(fmt.Sprintf("Destroying %s will wait for the operation it is running", id.ValueString())),
			redactDiagnosticText(fmt.Sprintf("The cluster was `%s` at the last refresh. The platform deletes a cluster "+
				"only once it is `active` or `failed`, and `on_destroy_busy` is `wait`, so the destroy waits for "+
				"the running operation to finish and then deletes the cluster. That can take as long as the "+
				"operation does, up to the delete timeout. If the operation outlasts it, nothing is deleted.", from)))
		return
	}
	// The id is the platform's word, so it's escaped.
	diags.AddWarning(redactDiagnosticText(fmt.Sprintf("Destroying %s will cancel the operation it is running", id.ValueString())),
		redactDiagnosticText(fmt.Sprintf("The cluster was `%s` at the last refresh. The platform deletes a cluster "+
			"only once it is `active` or `failed`, so the destroy cancels the running operation first and "+
			"then deletes the cluster. Whatever that operation was doing will not finish, and a cancelled "+
			"upgrade leaves the cluster `failed`, which the platform does not upgrade again. If the "+
			"destroy then fails, running it again deletes the `failed` cluster.\n\nTo let the operation finish, wait "+
			"until the cluster reads `active` and plan again, or set `on_destroy_busy = \"wait\"` and apply it "+
			"before destroying. That apply sends nothing and doesn't wait.%s", from,
			busyUntaintAdvice(record.recoversUnattended(onCreate)))))
}

// startDelete sends deleteCluster and reports whether there is a delete to
// wait for. Only Delete calls this: no plan, refresh or update ever cancels. A
// delete is asked at most maxDeleteAsks times, but one that follows a wait for
// an operation doesn't count, since another run can start an operation in the gap.
func (r *clusterResource) startDelete(ctx context.Context, h heldCluster, onBusy string, keep bool, mark createRecord, diags *diag.Diagnostics) bool {
	d := &clusterDelete{r: r, h: h, onBusy: onBusy, keep: keep, mark: mark, diags: diags}
	d.read = h.nowReader(d.observe)
	defer d.reportAnother()
	ctx = h.withResendConfirm(ctx, d.read, "the cluster under the id isn't the one this state holds")
	if next := d.preread(ctx); next != deleteNextAsk {
		return next == deleteNextWait
	}
	return d.ask(ctx)
}

// clusterDelete is one destroy's delete. It owns the reads, the bounded asks,
// the waits that don't count against them and whether an operation was
// already cancelled, so none of that outlives the Delete call.
type clusterDelete struct {
	r      *clusterResource
	h      heldCluster
	onBusy string
	keep   bool
	mark   createRecord
	diags  *diag.Diagnostics
	read   clusterNowRead

	asked, waits int
	cancelled    bool
	refused      *k0rdent.DeleteClusterResponse
	// another is the UID of a cluster read under the id that isn't this one,
	// and gone a read that found none. Either ends the destroy.
	another string
	gone    bool
}

// deleteNext is what one step of a destroy leaves it to do.
type deleteNext uint8

const (
	// deleteNextStop has nothing to wait for, deleted or refused.
	deleteNextStop deleteNext = iota
	// deleteNextWait has a delete under way to wait out.
	deleteNextWait
	// deleteNextAsk sends deleteCluster (again).
	deleteNextAsk
)

func (d *clusterDelete) observe(_ context.Context, a clusterAnswer) (clusterNow, error) {
	if a.kind == clusterGone {
		d.gone = true
		return clusterNow{}, nil
	}
	now := a.snapshot()
	if d.mark.failed() && (a.kind != clusterSame || !d.mark.matchesOperation(now)) {
		return clusterNow{}, errors.New("the cluster changed since the plan. Plan again before deleting it")
	}
	switch a.kind {
	case clusterAnother:
		d.another = a.uid
		return clusterNow{another: d.another}, nil
	case clusterNoUID:
		return clusterNow{}, errors.New("the cluster read returned no UID, so the recorded UID can't be confirmed. Plan again before deleting it")
	}
	return now, nil
}

func (d *clusterDelete) reportAnother() {
	if d.another != "" {
		addAnotherObjectAtDestroy(d.diags, nameCluster, d.h.id, d.h.uid, d.another)
	}
}

// preread reads the cluster before any DELETE. A destroy that stopped waiting
// left the cluster `deleting`, and another DELETE is answered 409, so that
// delete is waited out. Without a held UID a failed read is left to the
// DELETE, but with one the read is what tells this cluster from another made
// under the id.
func (d *clusterDelete) preread(ctx context.Context) deleteNext {
	now, err := d.read(ctx)
	switch {
	case err != nil && d.h.uid != "":
		addWaitError(d.diags, "Could not read the cluster before deleting it", err)
		return deleteNextStop
	case err != nil:
		return deleteNextAsk
	case !now.found:
		return deleteNextStop
	case now.state == k0rdent.ClusterStateDeleting:
		tflog.Info(ctx, "the cluster is already being deleted, so that delete is waited out rather than sent again",
			map[string]any{nameCluster: d.h.id})
		return deleteNextWait
	}
	return deleteNextAsk
}

// ask sends deleteCluster until the platform takes it, refuses it for good or
// the cluster under the id stops being this one.
func (d *clusterDelete) ask(ctx context.Context) bool {
	for d.asked < maxDeleteAsks {
		if d.another != "" || d.gone {
			return false
		}
		if next := d.send(ctx); next != deleteNextAsk {
			return next == deleteNextWait
		}
	}
	addAPIError(d.diags, opDeleteCluster, d.refused.HTTPResponse, d.refused.Body, nil)
	return false
}

func (d *clusterDelete) send(ctx context.Context) deleteNext {
	deleted, err := d.r.meta.Client.DeleteClusterWithResponse(ctx, d.h.target.region, d.h.target.project, d.h.id)
	if next, decided := d.confirmUnanswered(ctx, deleted, err); decided {
		return next
	}
	switch {
	case err != nil:
		addAPIError(d.diags, opDeleteCluster, nil, nil, err)
		return deleteNextStop
	case isNotFound(deleted.HTTPResponse, deleted.Body):
		return deleteNextStop
	case deleted.HTTPResponse != nil && deleted.HTTPResponse.StatusCode < 300:
		return deleteNextWait
	case deleted.HTTPResponse == nil || deleted.HTTPResponse.StatusCode != http.StatusConflict:
		addAPIError(d.diags, opDeleteCluster, deleted.HTTPResponse, deleted.Body, nil)
		return deleteNextStop
	}
	d.refused = deleted
	return d.afterConflict(ctx)
}

// confirmUnanswered reads the held UID after a DELETE the platform didn't
// answer. The transport doesn't resend this (confirmBeforeResend), so the read
// says what it did: settled under it means nothing landed and the DELETE goes
// again, and one that did land is answered 409. It reports false when the
// answer is left to the ordinary handling.
func (d *clusterDelete) confirmUnanswered(ctx context.Context, deleted *k0rdent.DeleteClusterResponse, err error) (deleteNext, bool) {
	var answer *http.Response
	if deleted != nil {
		answer = deleted.HTTPResponse
	}
	if d.h.uid == "" || !unanswered(answer, err) || ctx.Err() != nil {
		return deleteNextStop, false
	}
	current, readErr := d.read(ctx)
	// Only a 504 or a drop is sent again here: the transport already
	// resent a 429 or a 503 as far as it would.
	settled := (current.state == k0rdent.ClusterStateActive || current.state == k0rdent.ClusterStateFailed) &&
		gatewayOrDrop(answer, err)
	switch {
	case readErr != nil:
		return deleteNextStop, false
	case !current.found:
		return deleteNextStop, true
	case current.state == k0rdent.ClusterStateDeleting:
		return deleteNextWait, true
	case settled && d.asked+1 < maxDeleteAsks:
		d.asked++
		return deleteNextAsk, true
	case settled:
		addAdvisedError(d.diags, "Could not delete the cluster", fmt.Sprintf("The platform didn't say whether it "+
			"took the delete, %d times, and the cluster still reads `%s` under the UID this state holds. "+
			"Nothing more was sent. Run `terraform destroy` again: it reads the cluster first, and waits "+
			"for a delete already under way.", maxDeleteAsks, current.state), deleteAnswer(answer, deleted, err))
		return deleteNextStop, true
	}
	return deleteNextStop, false
}

// afterConflict reads the cluster again once the platform refused the delete
// with a 409, and cancels or waits out a running operation as
// `on_destroy_busy` says.
func (d *clusterDelete) afterConflict(ctx context.Context) deleteNext {
	current, err := d.read(ctx)
	if err != nil {
		addWaitError(d.diags, "Could not read the cluster after the platform refused to delete it", err)
		return deleteNextStop
	}
	if !current.found {
		return deleteNextStop
	}
	switch afterRefusedDelete(current.state, d.cancelled, d.onBusy) {
	case deleteWaits:
		return deleteNextWait
	case deleteAsksAgain:
		d.asked++
	case deleteGivesUp:
		addAPIError(d.diags, opDeleteCluster, d.refused.HTTPResponse, d.refused.Body, nil)
		return deleteNextStop
	case deleteCancelsFirst:
		if !d.r.cancelOperation(ctx, d.h.target, d.h.id, d.read, current, d.diags) {
			return deleteNextStop
		}
		d.cancelled = true
		d.asked++
	case deleteAwaitsOperation:
		if !d.r.awaitOperation(ctx, d.h.id, d.read, current, d.waits, d.keep, d.diags) {
			return deleteNextStop
		}
		d.waits++
	default:
		addWaitError(d.diags, "Could not delete the cluster", unknownStateError(nameCluster, string(current.state)))
		return deleteNextStop
	}
	return deleteNextAsk
}

// gatewayOrDrop is an answer that doesn't say whether the platform acted: a
// 502, a 504 or a connection dropped before any answer.
func gatewayOrDrop(resp *http.Response, err error) bool {
	if err != nil {
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
	}
	return resp != nil && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
}

func deleteAnswer(resp *http.Response, deleted *k0rdent.DeleteClusterResponse, err error) error {
	if err != nil || deleted == nil {
		return err
	}
	return k0rdent.CheckResponse(resp, deleted.Body)
}

// maxDeleteAsks is how many deleteCluster calls a destroy sends before it
// reports the refusal, not counting those that follow a wait.
const maxDeleteAsks = 3

// awaitOperation waits for a `creating` or `updating` cluster to finish its
// operation, for a destroy told not to cancel it, and reports whether the delete
// can be asked again. Where it lands isn't judged: `active` and `failed` are both
// states the platform deletes from, and each wait after the first pauses longer,
// jittered.
func (r *clusterResource) awaitOperation(ctx context.Context, id string, read func(context.Context) (clusterNow, error), now clusterNow, waited int, keep bool, diags *diag.Diagnostics) bool {
	const summary = "The cluster's operation did not finish before the destroy timed out"
	advice := awaitTimedOutAdvice(string(now.state), keep)
	if waited > 0 {
		if err := sleepOrCancel(ctx, fullJitter(backoffCeiling(r.meta.Wait, waited-1, time.Minute))); err != nil {
			addAdvisedError(diags, summary, advice, err)
			return false
		}
	}
	tflog.Info(ctx, "waiting for the cluster's in-flight operation to finish so that it can be deleted",
		map[string]any{nameCluster: id, nameState: string(now.state), nameExecution: now.execution, "waited": waited})
	err := waitFor(ctx, r.meta.Wait, "the cluster's operation to finish", func(ctx context.Context) (bool, error) {
		after, readErr := read(ctx)
		if readErr != nil || !after.found {
			return !after.found, readErr
		}
		return probeVerdict(settledAfterCancel(after.state))
	})
	if err != nil {
		addClusterWaitError(diags, summary, advice, err)
		return false
	}
	return true
}

// cancelOperation cancels the operation a `creating` or `updating` cluster is
// running, waits for it to settle, and reports whether the delete can be asked
// again. The platform cancels only the operation a request names by execution id,
// and a cluster that began another refuses the stale id with a 409, so the
// destroy cancels the one now running, once.
func (r *clusterResource) cancelOperation(ctx context.Context, target clusterTarget, id string, read func(context.Context) (clusterNow, error), now clusterNow, diags *diag.Diagnostics) bool {
	from := now.state
	fields := map[string]any{nameCluster: id, nameState: string(from), nameExecution: now.execution}
	tflog.Info(ctx, "cancelling the cluster's in-flight operation so that it can be deleted", fields)

	refusedOnce := false
	for {
		if now.execution == "" {
			// The contract requires an id, and a cancel without one is a 400.
			addAdvisedError(diags, "Could not cancel the cluster's in-flight operation", fmt.Sprintf(
				"The cluster is `%s`, and the platform deletes a cluster only once it is `active` or `failed`, "+
					"so the destroy cancels the running operation first. The platform cancels an operation only "+
					"by the id in the cluster's `operation.executionId`, and the cluster names none, so there "+
					"was nothing to cancel. Nothing was deleted and the cluster stays in state. Once the "+
					"cluster names its operation, or settles, the destroy can be run again.", from),
				fmt.Errorf("the cluster is %s and reports no operation.executionId", from))
			return false
		}
		got, err := r.meta.Client.CancelClusterWithResponse(ctx, target.region, target.project, id,
			k0rdent.CancelClusterJSONRequestBody{ExecutionId: now.execution})
		if err != nil {
			addAPIError(diags, "cancel the cluster's in-flight operation", nil, nil, err)
			return false
		}
		// 202 is the stop requested, with the cluster still winding down; 200
		// is a retry of a cancel that already settled. The wait below covers
		// both.
		if got.JSON200 != nil || got.JSON202 != nil {
			break
		}
		if isNotFound(got.HTTPResponse, got.Body) {
			return false
		}
		advice := fmt.Sprintf("The cluster is `%s`, and the platform deletes a cluster only once it is `active` "+
			"or `failed`, so the destroy cancels the running operation first. The platform refused the cancel. "+
			"Nothing was deleted and the cluster stays in state, so the destroy can be run again.", from)
		if got.HTTPResponse != nil && got.HTTPResponse.StatusCode == http.StatusConflict {
			// The operation may have finished on its own, another delete may have
			// started, or the cluster may run another operation the stale id can't name.
			again, readErr := read(ctx)
			if readErr == nil && again.another != "" {
				return true // another cluster holds the id: the caller stops
			}
			if readErr == nil && (!again.found || !cancellable(again.state)) {
				tflog.Info(ctx, "the operation ended before it could be cancelled", fields)
				return true
			}
			if readErr == nil && again.execution != "" && again.execution != now.execution {
				if !refusedOnce {
					tflog.Info(ctx, "the cluster began another operation before the cancel, cancelling that one",
						map[string]any{nameCluster: id, "was": now.execution, "now": again.execution})
					refusedOnce = true
					now = again
					from = again.state
					continue
				}
				advice = fmt.Sprintf("The cluster is `%s`. The destroy cancels the running operation first, and "+
					"the platform cancels only the operation a request names. The cluster began another "+
					"operation twice while the provider was cancelling: it now runs `%s`. Nothing was deleted "+
					"and the cluster stays in state. Wait for the cluster to settle, then run the destroy "+
					"again.", again.state, again.execution)
			}
		}
		refusal := k0rdent.CheckResponse(got.HTTPResponse, got.Body)
		if refusal == nil {
			refusal = answeredWithout(got.HTTPResponse, nameCluster)
		}
		addAdvisedError(diags, "Could not cancel the cluster's in-flight operation", advice, refusal)
		return false
	}

	tflog.Info(ctx, "the platform accepted the cancel of the cluster's in-flight operation", fields)

	var after clusterNow
	err := waitFor(ctx, r.meta.Wait, "the cancelled cluster to settle", func(ctx context.Context) (bool, error) {
		var readErr error
		after, readErr = read(ctx)
		if readErr != nil || !after.found {
			return !after.found, readErr
		}
		return probeVerdict(settledAfterCancel(after.state))
	})
	if err != nil {
		addAdvisedError(diags, "The cluster did not settle after its operation was cancelled", fmt.Sprintf(
			"The platform accepted the cancel of `%s`, and that isn't undone. Nothing was deleted, and the "+
				"cluster stays in state. Run `terraform destroy` again: it reads the cluster first, and "+
				"deletes it once it settles.", now.execution), err)
		return false
	}
	if after.another == "" {
		warnCancelEnded(diags, from, now, after)
	}
	return true
}

// cancelEnd is how an accepted cancel ended, read from the operation the settled
// cluster reports. An accepted cancel can still lose the race: API v1.3.0-rc.2
// answered one 202 `cancelling`, then settled the cluster `active`.
type cancelEnd int

const (
	// cancelEndUnknown is a cluster that's gone, or that names another
	// operation or no status, so how the cancel ended can't be read.
	cancelEndUnknown cancelEnd = iota
	// cancelEndCancelled is an operation that reads `cancelled`: it stopped.
	cancelEndCancelled
	// cancelEndFinished is one that reads `succeeded`: it finished before
	// the cancel took effect.
	cancelEndFinished
	// cancelEndFailed is one that reads `failed`: it failed on its own first.
	cancelEndFailed
)

func cancelEndOf(was, after clusterNow) cancelEnd {
	if !after.found || (after.execution != "" && after.execution != was.execution) {
		return cancelEndUnknown
	}
	switch after.status {
	case k0rdent.OperationStatusCancelled:
		return cancelEndCancelled
	case k0rdent.OperationStatusSucceeded:
		return cancelEndFinished
	case k0rdent.OperationStatusFailed:
		return cancelEndFailed
	default:
		return cancelEndUnknown
	}
}

// warnCancelEnded reports how the cancel ended. The destroy deletes the cluster
// either way, so each ends in a warning.
func warnCancelEnded(diags *diag.Diagnostics, from k0rdent.ClusterState, was, after clusterNow) {
	asked := fmt.Sprintf("The cluster was `%s`, and the platform deletes a cluster only once nothing is running "+
		"on it, so the provider asked it to cancel that operation (`%s`) before deleting the cluster. ",
		from, was.execution)
	summary, detail := "", ""
	switch cancelEndOf(was, after) {
	case cancelEndCancelled:
		summary = "Cancelled the cluster's in-flight operation to destroy it"
		detail = "The operation reads `cancelled`: whatever it was doing did not finish."
	case cancelEndFinished:
		summary = "The cluster's operation finished before the cancel took effect"
		detail = fmt.Sprintf("The platform accepted the cancel, but the operation reads `succeeded` and the "+
			"cluster `%s`: what it was doing landed. Nothing was cancelled. The destroy deletes the cluster "+
			"as the operation left it.", after.state)
	case cancelEndFailed:
		summary = "The cluster's operation failed before the cancel took effect"
		detail = fmt.Sprintf("The platform accepted the cancel, but the operation reads `failed` and the "+
			"cluster `%s`: it failed on its own first. Nothing was cancelled. The destroy deletes the "+
			"cluster.", after.state)
	default:
		summary = "Asked the platform to cancel the cluster's in-flight operation to destroy it"
		detail = "The platform accepted the cancel. " + unknownCancelEnd(after) + " The destroy deletes the cluster."
	}
	diags.AddWarning(summary, redactDiagnosticText(asked+detail))
}

func unknownCancelEnd(after clusterNow) string {
	switch {
	case !after.found:
		return "The cluster was gone by the next read, so how the cancel ended can't be read."
	case after.execution != "":
		return fmt.Sprintf("The cluster then read `%s`, with operation `%s` reading `%s`, so how the cancel "+
			"ended can't be read from it.", after.state, after.execution, after.status)
	default:
		return fmt.Sprintf("The cluster then read `%s` and named no operation, so how the cancel ended "+
			"can't be read from it.", after.state)
	}
}

func readClusterNow(ctx context.Context, client *k0rdent.ClientWithResponses, target clusterTarget, id string) (clusterNow, error) {
	h := heldCluster{client: client, target: target, id: id}
	return h.nowReader(func(_ context.Context, a clusterAnswer) (clusterNow, error) {
		return a.snapshot(), nil
	})(ctx)
}

// deleteStep is what a destroy does once the platform has refused the delete
// with a 409 and the cluster has been read again.
type deleteStep int

const (
	// deleteUnrecognised is a state the contract does not name.
	deleteUnrecognised deleteStep = iota
	// deleteWaits is a delete already running, which the destroy waits for.
	deleteWaits
	// deleteAsksAgain is a cluster that has settled since the refusal.
	deleteAsksAgain
	// deleteCancelsFirst is an operation in flight. The platform deletes a
	// cluster only from `active` or `failed`, and its 409 names cancelCluster
	// as the remedy.
	deleteCancelsFirst
	// deleteGivesUp is an operation in flight after one was already
	// cancelled, so the refusal is the answer.
	deleteGivesUp
	// deleteAwaitsOperation is an operation in flight that the destroy was
	// told to wait for, with `on_destroy_busy = "wait"`, rather than cancel.
	deleteAwaitsOperation
)

// cancelled says whether this destroy has cancelled an operation already, and
// onBusy is what `on_destroy_busy` asks of an operation in flight.
func afterRefusedDelete(state k0rdent.ClusterState, cancelled bool, onBusy string) deleteStep {
	switch state {
	case k0rdent.ClusterStateDeleting, k0rdent.ClusterStateDeleted:
		return deleteWaits
	case k0rdent.ClusterStateActive, k0rdent.ClusterStateFailed:
		return deleteAsksAgain
	case k0rdent.ClusterStateCreating, k0rdent.ClusterStateUpdating:
		switch {
		case onBusy == destroyWaits:
			return deleteAwaitsOperation
		case cancelled:
			return deleteGivesUp
		}
		return deleteCancelsFirst
	default:
		return deleteUnrecognised
	}
}
