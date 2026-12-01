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

// What a timed-out cluster change tells the user. Nothing is undone on a
// failed wait, so the operation keeps running. A destroy cancels it to delete
// the cluster, when `on_destroy_busy` lets it, whether it's `terraform
// destroy` or the destroy that starts an apply replacing the cluster. The
// cancel action cancels it and keeps the cluster. Nothing else does. A create
// whose wait stops is resume.go's to report.
var (
	changeKeepsRunning = "The change is still running on the platform, and the provider does not " +
		"cancel it on a failed wait. The next plan reads where it got to. `terraform destroy` cancels " +
		"it and removes the cluster, unless `on_destroy_busy` is `wait`, when it waits for the change " +
		"to finish first. The `" + ResourceName(clusterCancelOperationActionSuffix) +
		"` action cancels it and keeps the cluster, which the platform then settles `failed`."
)

// addClusterWaitError reports a failed cluster wait, with advice when it timed
// out on a change still running. One that stopped on `failed` isn't running,
// and the plan's warning for a `failed` cluster gives the ways out (warnFailed).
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

// warnOnBusyDestroy tells a plan that destroys a cluster, or replaces it,
// what the destroy will do with the operation the cluster is running: cancel
// it, or wait for it, as `on_destroy_busy` says.
//
// The apply says so too once it cancels, but the approval comes first. Mature
// providers wait for the operation: GKE's delete waits for the cluster to come
// to rest, and EKS's retries while an update is in progress. By default this
// one cancels, because the platform offers cancelCluster as the way to delete
// a cluster wedged mid-operation and a destroy that waits would never end on
// one. The cost is that whatever the operation was doing won't finish, so
// it's said before the approval, not after. A destroy told to wait can take as
// long as the operation does, which is said too. It reads state as of the last
// refresh, so an operation started since is only reported by the apply. It
// can't see a tainted cluster that's being replaced either: Terraform plans
// that replacement with a null prior state, so the plan looks like a create,
// and createGuard's warning names the cancel instead.
func warnOnBusyDestroy(ctx context.Context, st tfsdk.State, private privateState, diags *diag.Diagnostics) {
	var prior, id, onBusy, onCreate types.String
	// Not worth failing a plan over: a state that can't be read warns nobody.
	if st.GetAttribute(ctx, path.Root("state"), &prior).HasError() ||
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
	// Local: decided from prior state, no request made. The id is the
	// platform's word, so it's escaped.
	diags.AddWarning(redactDiagnosticText(fmt.Sprintf("Destroying %s will cancel the operation it is running", id.ValueString())),
		redactDiagnosticText(fmt.Sprintf("The cluster was `%s` at the last refresh. The platform deletes a cluster "+
			"only once it is `active` or `failed`, so the destroy cancels the running operation first and "+
			"then deletes the cluster. Whatever that operation was doing will not finish, and a cancelled "+
			"upgrade leaves the cluster `failed`, which the platform does not upgrade again. If the "+
			"destroy then fails, running it again deletes the `failed` cluster.\n\nTo let the operation finish, wait "+
			"until the cluster reads `active` and plan again, or set `on_destroy_busy = \"wait\"` and apply it "+
			"before destroying. That apply sends nothing and doesn't wait.%s", from,
			busyUntaintAdvice(recoversUnattended(ctx, private, onCreate)))))
}

// startDelete sends deleteCluster and reports whether there is a delete to
// wait for.
//
// What each state means after a refused delete is afterRefusedDelete's call. A
// destroy is the user asking for the cluster to go, so it cancels an
// operation in flight and asks again, or, with `on_destroy_busy = "wait"`,
// waits for the operation to finish and asks again. Only Delete calls this:
// no plan, refresh or update ever cancels.
//
// A delete is asked at most maxDeleteAsks times, but one that follows a wait
// for an operation doesn't count. Another run can start an operation between
// the cluster settling and the delete, and a destroy told to wait keeps
// waiting for as long as the delete timeout allows, pausing longer before
// each wait after the first so that it doesn't spin against a cluster that
// keeps changing.
//
// held is the uid the row holds, "" for none. A cancel and a delete go by id,
// so every read before one checks the uid: a cluster under the id with
// another uid reads as gone, and nothing more is sent. See own_object.go.
func (r *clusterResource) startDelete(ctx context.Context, target clusterTarget, id, held, onBusy string, keep bool, mark failedCreateMark, diags *diag.Diagnostics) bool {
	var refused *k0rdent.DeleteClusterResponse
	cancelled := false
	waits := 0
	another := ""
	gone := false
	read := func(ctx context.Context) (clusterNow, error) {
		now, err := r.clusterNow(ctx, target, id)
		if err == nil && !now.found {
			gone = true
		}
		// An authoritative 404 ends a replacement's delete as it ends any other.
		if err == nil && now.found && !mark.missing() && !mark.matches(now) {
			return clusterNow{}, errors.New("the cluster changed since the plan. Plan again before deleting it")
		}
		if err == nil && now.found && held != "" {
			if now.uid == "" {
				return clusterNow{}, errors.New("the cluster read returned no UID, so the recorded UID can't be confirmed. Plan again before deleting it")
			}
			if now.uid != held {
				another = now.uid
				return clusterNow{another: now.uid}, nil
			}
		}
		return now, err
	}
	defer func() {
		if another != "" {
			addAnotherObjectAtDestroy(diags, "cluster", id, held, another)
		}
	}()
	if held != "" {
		ctx = confirmBeforeResend(ctx, func(ctx context.Context) error {
			now, err := read(ctx)
			if err == nil && !now.found {
				err = errors.New("the cluster under the id isn't the one this state holds")
			}
			return err
		})
	}
	// A destroy that stopped waiting left the cluster `deleting`, and this one
	// waits for that delete rather than send another, which the platform
	// answers 409. A failed read leaves it to the DELETE, as before, unless
	// the row holds a uid: then the read is what tells this cluster from
	// another made under the id, and no DELETE goes out unchecked.
	now, err := read(ctx)
	if err != nil && held != "" {
		addWaitError(diags, "Could not read the cluster before deleting it", err)
		return false
	}
	if err == nil {
		switch {
		case !now.found:
			return false // already gone
		case now.state == k0rdent.ClusterStateDeleting:
			tflog.Info(ctx, "the cluster is already being deleted, so that delete is waited out rather than sent again",
				map[string]any{"cluster": id})
			return true
		}
	}
	for asked := 0; asked < maxDeleteAsks; {
		if another != "" || gone {
			return false
		}
		deleted, err := r.meta.Client.DeleteClusterWithResponse(ctx, target.region, target.project, id)
		var answer *http.Response
		if deleted != nil {
			answer = deleted.HTTPResponse
		}
		if held != "" && unanswered(answer, err) && ctx.Err() == nil {
			// The transport doesn't resend this (confirmBeforeResend), so a read
			// of the held UID says what it did. Still settled under the held UID,
			// nothing landed, and the DELETE goes again. One that did land and
			// meets this resend is answered 409, which the path below waits out.
			current, readErr := read(ctx)
			// Only a gateway timeout or a drop is sent again here. The
			// transport already resent a 429 or a 503 as far as it would.
			settled := (current.state == k0rdent.ClusterStateActive || current.state == k0rdent.ClusterStateFailed) &&
				gatewayOrDrop(answer, err)
			switch {
			case readErr != nil:
			case !current.found || current.state == k0rdent.ClusterStateDeleting:
				return current.found
			case settled && asked+1 < maxDeleteAsks:
				asked++
				continue
			case settled:
				addAdvisedError(diags, "Could not delete the cluster", fmt.Sprintf("The platform didn't say whether it "+
					"took the delete, %d times, and the cluster still reads `%s` under the UID this state holds. "+
					"Nothing more was sent. Run `terraform destroy` again: it reads the cluster first, and waits "+
					"for a delete already under way.", maxDeleteAsks, current.state), deleteAnswer(answer, deleted, err))
				return false
			}
		}
		switch {
		case err != nil:
			addAPIError(diags, "delete the cluster", nil, nil, err)
			return false
		case isNotFound(deleted.HTTPResponse, deleted.Body):
			return false // already gone
		case deleted.HTTPResponse != nil && deleted.HTTPResponse.StatusCode < 300:
			return true
		case deleted.HTTPResponse == nil || deleted.HTTPResponse.StatusCode != http.StatusConflict:
			addAPIError(diags, "delete the cluster", deleted.HTTPResponse, deleted.Body, nil)
			return false
		}
		refused = deleted

		current, err := read(ctx)
		if err != nil {
			addWaitError(diags, "Could not read the cluster after the platform refused to delete it", err)
			return false
		}
		if !current.found {
			return false
		}
		switch afterRefusedDelete(current.state, cancelled, onBusy) {
		case deleteWaits:
			return true
		case deleteAsksAgain:
			asked++
		case deleteGivesUp:
			addAPIError(diags, "delete the cluster", refused.HTTPResponse, refused.Body, nil)
			return false
		case deleteCancelsFirst:
			if !r.cancelOperation(ctx, target, id, read, current, diags) {
				return false
			}
			cancelled = true
			asked++
		case deleteAwaitsOperation:
			if !r.awaitOperation(ctx, id, read, current, waits, keep, diags) {
				return false
			}
			waits++
		default:
			addWaitError(diags, "Could not delete the cluster", unknownStateError("cluster", string(current.state)))
			return false
		}
	}
	addAPIError(diags, "delete the cluster", refused.HTTPResponse, refused.Body, nil)
	return false
}

// gatewayOrDrop is an answer that doesn't say whether the platform acted: a
// 502, a 504 or a connection dropped before any answer.
func gatewayOrDrop(resp *http.Response, err error) bool {
	if err != nil {
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
	}
	return resp != nil && (resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusGatewayTimeout)
}

// deleteAnswer is the error a DELETE's answer stands for.
func deleteAnswer(resp *http.Response, deleted *k0rdent.DeleteClusterResponse, err error) error {
	if err != nil || deleted == nil {
		return err
	}
	return k0rdent.CheckResponse(resp, deleted.Body)
}

// maxDeleteAsks is how many times a destroy sends deleteCluster before it
// reports the refusal, not counting those that follow a wait for an operation.
const maxDeleteAsks = 3

// awaitOperation waits for a `creating` or `updating` cluster to finish its
// operation, for a destroy told not to cancel it. It reports whether the
// delete can be asked again. waited is how many operations this destroy has
// already waited out, and each wait after the first starts after a longer,
// jittered pause.
//
// Where the operation lands isn't judged here. `active` and `failed` are both
// states the platform deletes from, and a delete another run started is
// waited for by the delete that follows. read is startDelete's read of the
// cluster.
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
		map[string]any{"cluster": id, "state": string(now.state), "execution": now.execution, "waited": waited})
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

// clusterNow is what a destroy needs to know about a cluster: whether it
// exists, its lifecycle state, and the operation it's running.
type clusterNow struct {
	found bool
	state k0rdent.ClusterState
	// execution is `operation.executionId`, the id a cancel has to name.
	execution string
	// status is `operation.status`, which reads `cancelled` once a cancel
	// has settled the cluster.
	status      k0rdent.OperationStatus
	completed   time.Time
	uid, reason string
	// another is the uid of a cluster under the id that isn't the row's,
	// which a destroy reads as its own being gone.
	another string
}

// cancelOperation cancels the operation a `creating` or `updating` cluster is
// running and waits for the cluster to settle. It reports whether the delete
// can be asked again.
//
// The platform cancels only the operation the request names, by the
// execution id read from the cluster just before. A cluster that began
// another operation since then refuses the stale id with a 409, so a destroy
// reads it again and cancels the operation now running, once. An operation
// that moves on a second time is left to the user rather than chased. read is
// startDelete's read of the cluster.
func (r *clusterResource) cancelOperation(ctx context.Context, target clusterTarget, id string, read func(context.Context) (clusterNow, error), now clusterNow, diags *diag.Diagnostics) bool {
	from := now.state
	fields := map[string]any{"cluster": id, "state": string(from), "execution": now.execution}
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
			// The operation may have finished on its own since the delete was
			// refused, another delete may have started, or the cluster may
			// have begun another operation, which the stale id can't name.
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
						map[string]any{"cluster": id, "was": now.execution, "now": again.execution})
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
			refusal = answeredWithout(got.HTTPResponse, "cluster")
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

// cancelEnd is how an accepted cancel ended, read from the operation the
// settled cluster reports. An accepted cancel can still lose the race: API
// v1.3.0-rc.2 answered one 202 `cancelling`, then settled the cluster
// `active` with its operation `succeeded`.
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

// cancelEndOf reads how the cancel of was's operation ended from after, the
// cluster once it settled.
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

// warnCancelEnded tells a destroy how the cancel it sent ended, from the
// operation the settled cluster reports. The destroy deletes the cluster
// either way, so each is a warning.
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

// unknownCancelEnd says what the settled cluster showed when it doesn't say
// how the cancel ended.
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

// clusterNow reads the cluster's lifecycle state and the operation it's
// running, reporting a 404 as not found.
func (r *clusterResource) clusterNow(ctx context.Context, target clusterTarget, id string) (clusterNow, error) {
	return readClusterNow(ctx, r.meta.Client, target, id)
}

// readClusterNow is clusterNow for any caller holding a client: the destroy's
// cancel and the cancel action read a cluster the same way.
func readClusterNow(ctx context.Context, client *k0rdent.ClientWithResponses, target clusterTarget, id string) (clusterNow, error) {
	got, err := client.GetClusterWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil {
		return clusterNow{}, err
	}
	if isNotFound(got.HTTPResponse, got.Body) {
		return clusterNow{}, nil
	}
	if got.JSON200 == nil {
		if err := k0rdent.CheckResponse(got.HTTPResponse, got.Body); err != nil {
			return clusterNow{}, err
		}
		return clusterNow{}, answeredWithout(got.HTTPResponse, "cluster")
	}
	return snapshotOfCluster(*got.JSON200), nil
}

func snapshotOfCluster(c k0rdent.Cluster) clusterNow {
	out := clusterNow{found: true, uid: uidOf(c.Uid), reason: reasonString(c.StateReason)}
	if c.State != nil {
		out.state = *c.State
	}
	if op := c.Operation; op != nil {
		if op.ExecutionId != nil {
			out.execution = *op.ExecutionId
		}
		if op.Status != nil {
			out.status = *op.Status
		}
		if op.CompletedAt != nil {
			out.completed = *op.CompletedAt
		}
	}
	return out
}
