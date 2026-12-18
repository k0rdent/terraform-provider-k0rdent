package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const opDeleteCluster = "delete the cluster"

var (
	changeKeepsRunning = "The change is still running on the platform, and the provider does not " +
		"cancel it on a failed wait. The next plan reads where it got to. `terraform destroy` cancels " +
		"it and removes the cluster, unless `on_destroy_busy` is `wait`, when it waits for the change " +
		"to finish first. The `" + ResourceName(clusterCancelOperationActionSuffix) +
		"` action cancels it and keeps the cluster, which the platform then settles `failed`, or, from API " +
		"v1.3.1, `active` with its old node counts after a scale it stopped before it changed the cluster."
)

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

func warnOnBusyDestroy(ctx context.Context, st tfsdk.State, record createRecord, diags *diag.Diagnostics) {
	var prior, id, onBusy, onCreate types.String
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
		diags.AddWarning(redactDiagnosticText(fmt.Sprintf("Destroying %s will wait for the operation it is running", id.ValueString())),
			redactDiagnosticText(fmt.Sprintf("The cluster was `%s` at the last refresh. The platform deletes a cluster "+
				"only once it is `active` or `failed`, and `on_destroy_busy` is `wait`, so the destroy waits for "+
				"the running operation to finish and then deletes the cluster. That can take as long as the "+
				"operation does, up to the delete timeout. If the operation outlasts it, nothing is deleted.", from)))
		return
	}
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
	refused      behavior.Response
	another      string
	gone         bool
}

type deleteNext uint8

const (
	deleteNextStop deleteNext = iota
	deleteNextWait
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

func (d *clusterDelete) ask(ctx context.Context) bool {
	for d.asked < maxDeleteAsks {
		if d.another != "" || d.gone {
			return false
		}
		if next := d.send(ctx); next != deleteNextAsk {
			return next == deleteNextWait
		}
	}
	d.reportRefused(ctx)
	return false
}

func (d *clusterDelete) reportRefused(ctx context.Context) {
	reportDeleteOutcome(ctx, d.diags, nameCluster, k0rdent.CheckResponse(d.refused.HTTP, d.refused.Body), func() {
		addAPIError(d.diags, opDeleteCluster, d.refused.HTTP, d.refused.Body, nil)
	})
}

func (d *clusterDelete) send(ctx context.Context) deleteNext {
	answer, sendErr := d.r.meta.clusterScope().Client.DeleteCluster(ctx, d.h.target.region, d.h.target.project, d.h.id)
	resp, raw, err := sdkHTTPResult(answer, sendErr)
	status := statusOf(resp)
	if next, decided := d.confirmUnanswered(ctx, resp, raw, err); decided {
		return next
	}
	switch {
	case err != nil:
		reportDeleteAnswer(ctx, d.diags, nameCluster, err, func() {
			addAPIError(d.diags, opDeleteCluster, nil, nil, err)
		})
		return deleteNextStop
	case isNotFound(resp, raw):
		return deleteNextStop
	case status/100 == 2:
		return deleteNextWait
	case status != http.StatusConflict:
		reportDeleteAnswer(ctx, d.diags, nameCluster, k0rdent.CheckResponse(resp, raw), func() {
			addAPIError(d.diags, opDeleteCluster, resp, raw, nil)
		})
		return deleteNextStop
	}
	d.refused = answer
	return d.afterConflict(ctx)
}

func (d *clusterDelete) confirmUnanswered(ctx context.Context, answer *http.Response, raw []byte, err error) (deleteNext, bool) {
	if d.h.uid == "" || !unanswered(answer, err) || ctx.Err() != nil {
		return deleteNextStop, false
	}
	current, readErr := d.read(ctx)
	// Not a 429 or a 503: the transport already resent those as far as it would.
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
			"Nothing more was sent. %s", maxDeleteAsks, current.state, deleteCommandAdvice), deleteAnswer(answer, raw, err))
		return deleteNextStop, true
	}
	return deleteNextStop, false
}

func (d *clusterDelete) afterConflict(ctx context.Context) deleteNext {
	current, err := d.read(ctx)
	if err != nil {
		reportDeleteOutcome(ctx, d.diags, nameCluster, err, func() {
			addWaitError(d.diags, "Could not read the cluster after the platform refused to delete it", err)
		})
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
		d.reportRefused(ctx)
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
		unknown := unknownStateError(nameCluster, string(current.state))
		reportDeleteOutcome(ctx, d.diags, nameCluster, unknown, func() {
			addWaitError(d.diags, "Could not delete the cluster", unknown)
		})
		return deleteNextStop
	}
	return deleteNextAsk
}

func deleteAnswer(resp *http.Response, raw []byte, err error) error {
	if err != nil {
		return err
	}
	return k0rdent.CheckResponse(resp, raw)
}

const maxDeleteAsks = 3

func (r *clusterResource) awaitOperation(ctx context.Context, id string, read func(context.Context) (clusterNow, error), now clusterNow, waited int, keep bool, diags *diag.Diagnostics) bool {
	const summary = "The cluster's operation did not finish before the destroy timed out"
	advice := awaitTimedOutAdvice(string(now.state), keep)
	if waited > 0 {
		if err := sleepOrCancel(ctx, fullJitter(backoffCeiling(r.meta.Wait, waited-1, time.Minute))); err != nil {
			reportDeleteOutcome(ctx, diags, nameCluster, err, func() { addAdvisedError(diags, summary, advice, err) })
			return false
		}
	}
	tflog.Info(ctx, "waiting for the cluster's in-flight operation to finish so that it can be deleted",
		map[string]any{nameCluster: id, nameState: string(now.state), nameExecution: now.execution, "waited": waited})
	_, err := waitForClusterOperation(ctx, r.meta.Wait, "the cluster's operation to finish", read, nil)
	if err != nil {
		reportDeleteOutcome(ctx, diags, nameCluster, err, func() { addClusterWaitError(diags, summary, advice, err) })
		return false
	}
	return true
}

type destroyCancelNext int

const (
	reportCancelRefusal destroyCancelNext = iota
	proceedAfterCancel
	cancelAlreadySettled
	cancelMoved
)

func cancelAfterConflict(now, again clusterNow, readErr error) destroyCancelNext {
	switch {
	case readErr != nil:
		return reportCancelRefusal
	case again.another != "":
		return proceedAfterCancel
	case !again.found || !cancellable(again.state):
		return cancelAlreadySettled
	case again.execution != "" && again.execution != now.execution:
		return cancelMoved
	default:
		return reportCancelRefusal
	}
}

func (r *clusterResource) cancelOperation(ctx context.Context, target clusterTarget, id string, read func(context.Context) (clusterNow, error), now clusterNow, diags *diag.Diagnostics) bool {
	fields := map[string]any{nameCluster: id, nameState: string(now.state), nameExecution: now.execution}
	tflog.Info(ctx, "cancelling the cluster's in-flight operation so that it can be deleted", fields)

	refusedOnce := false
	for {
		if now.execution == "" {
			unnamed := fmt.Errorf("the cluster is %s and reports no operation.executionId", now.state)
			reportDeleteOutcome(ctx, diags, nameCluster, unnamed, func() {
				addAdvisedError(diags, "Could not cancel the cluster's in-flight operation", fmt.Sprintf(
					"The cluster is `%s`, and the platform deletes a cluster only once it is `active` or `failed`, "+
						"so the destroy cancels the running operation first. The platform cancels an operation only "+
						"by the id in the cluster's `operation.executionId`, and the cluster names none, so there "+
						"was nothing to cancel. Nothing was deleted and the cluster stays in state. Once the "+
						"cluster names its operation, or settles, the destroy can be run again.", now.state), unnamed)
			})
			return false
		}
		reply, _, cause := cancelCluster(ctx, r.meta.Client, target, id, now.execution)
		var moved clusterNow
		switch reply {
		case clusterCancelAccepted:
			tflog.Info(ctx, "the platform accepted the cancel of the cluster's in-flight operation", fields)
			return r.awaitDestroyCancel(ctx, read, now, diags)
		case clusterCancelGone:
			return false
		case clusterCancelUnanswered:
			reportDeleteOutcome(ctx, diags, nameCluster, cause, func() {
				addAPIError(diags, "cancel the cluster's in-flight operation", nil, nil, cause)
			})
			return false
		case clusterCancelConflict:
			again, readErr := read(ctx)
			switch cancelAfterConflict(now, again, readErr) {
			case proceedAfterCancel:
				return true
			case cancelAlreadySettled:
				tflog.Info(ctx, "the operation ended before it could be cancelled", fields)
				return true
			case cancelMoved:
				moved = again
			}
		}
		if moved.execution != "" && !refusedOnce {
			tflog.Info(ctx, "the cluster began another operation before the cancel, cancelling that one",
				map[string]any{nameCluster: id, "was": now.execution, "now": moved.execution})
			refusedOnce = true
			now = moved
			continue
		}
		reportDeleteOutcome(ctx, diags, nameCluster, cause, func() {
			addAdvisedError(diags, "Could not cancel the cluster's in-flight operation", destroyCancelAdvice(now, moved), cause)
		})
		return false
	}
}

func destroyCancelAdvice(now, moved clusterNow) string {
	if moved.execution != "" {
		return fmt.Sprintf("The cluster is `%s`. The destroy cancels the running operation first, and "+
			"the platform cancels only the operation a request names. The cluster began another "+
			"operation twice while the provider was cancelling: it now runs `%s`. Nothing was deleted "+
			"and the cluster stays in state. Wait for the cluster to settle, then run the destroy "+
			"again.", moved.state, moved.execution)
	}
	return fmt.Sprintf("The cluster is `%s`, and the platform deletes a cluster only once it is `active` "+
		"or `failed`, so the destroy cancels the running operation first. The platform refused the cancel. "+
		"Nothing was deleted and the cluster stays in state, so the destroy can be run again.", now.state)
}

func (r *clusterResource) awaitDestroyCancel(ctx context.Context, read clusterNowRead, now clusterNow, diags *diag.Diagnostics) bool {
	after, err := waitForClusterOperation(ctx, r.meta.Wait, "the cancelled cluster to settle", read, nil)
	if err != nil {
		reportDeleteOutcome(ctx, diags, nameCluster, err, func() {
			addAdvisedError(diags, "The cluster did not settle after its operation was cancelled", fmt.Sprintf(
				"The platform accepted the cancel of `%s`, and that isn't undone. Nothing was deleted, and the "+
					"cluster stays in state. Run `terraform destroy` again: it reads the cluster first, and "+
					"deletes it once it settles.", now.execution), err)
		})
		return false
	}
	if after.another == "" {
		warnCancelEnded(diags, now.state, now, after)
	}
	return true
}

type cancelEnd int

const (
	cancelEndUnknown cancelEnd = iota
	cancelEndCancelled
	cancelEndFinished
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

type deleteStep int

const (
	deleteUnrecognised deleteStep = iota
	deleteWaits
	deleteAsksAgain
	deleteCancelsFirst
	deleteGivesUp
	deleteAwaitsOperation
)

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
