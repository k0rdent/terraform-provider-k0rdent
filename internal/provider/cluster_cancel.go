package provider

import (
	"context"
	"errors"
	"fmt"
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
		"` action, " + actionsNeedTerraform + ", cancels it and keeps the cluster, which the platform then settles `failed`, or, from API " +
		"v1.3.1, `active` with its old node counts after a scale stopped before any change. A partially joined " +
		"scale-up settles `active` at the size that joined, and the next plan reads the node counts the platform retained."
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

func (d *clusterDelete) readThroughOutage(ctx context.Context) (now clusterNow, err error) {
	err = outlastReads(ctx, func() error {
		var readErr error
		now, readErr = d.read(ctx)
		return readErr
	})
	return now, err
}

func (d *clusterDelete) awaitOperation(ctx context.Context, now clusterNow) bool {
	r, id, read, waited, keep, diags := d.r, d.h.id, d.readThroughOutage, d.waits, d.keep, d.diags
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

func (d *clusterDelete) cancelOperation(ctx context.Context, now clusterNow) bool {
	r, target, id, read, diags := d.r, d.h.target, d.h.id, d.readThroughOutage, d.diags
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
				if !reportReplacementTokenRefusal(diags, cause) {
					addAPIError(diags, "cancel the cluster's in-flight operation", nil, nil, cause)
				}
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
	if !after.found || after.execution != was.execution {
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

// clusterDelete is one cluster destroy: the cluster it holds, how it treats
// a busy cluster, whether it keeps an unattended failure, the create record,
// and where it reports.
type clusterDelete struct {
	r      *clusterResource
	h      heldCluster
	onBusy string
	keep   bool
	mark   createRecord
	token  replacementToken
	diags  *diag.Diagnostics
	read   clusterNowRead

	waitOnly     bool
	asked, waits int
	cancelled    bool
	refused      behavior.Response
	another      string
	// anotherDeleting reports that the platform is deleting that other cluster.
	anotherDeleting bool
	gone            bool
	// freed is what the cluster gives back once it's gone.
	freed freedCapacity
}
