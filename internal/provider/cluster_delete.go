package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// start asks for the delete, or finds one already under way. It reports
// whether there is a delete to wait for.
func (d *clusterDelete) start(ctx context.Context) bool {
	h := d.h
	d.read = h.nowReader(d.observe)
	defer d.reportAnother(ctx)
	ctx = h.withResendConfirm(ctx, d.read, "the cluster under the id isn't the one this state holds")
	if next := d.preread(ctx); next != deleteNextAsk {
		return next == deleteNextWait
	}
	return d.ask(k0rdent.WithRequestOperation(ctx, "deleteCluster"))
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
	if d.mark.failed() && !d.waitOnly && a.kind == clusterSame && now.state == "" {
		return clusterNow{}, errors.New("the platform returned no state for the cluster. Nothing was deleted. Plan again once the platform reports its state")
	}
	if d.mark.failed() && !d.waitOnly && (a.kind != clusterSame || !d.mark.matchesOperation(now)) {
		return clusterNow{}, errors.New("the cluster changed since the plan. Plan again before deleting it")
	}
	switch a.kind {
	case clusterSame:
		if !goingAway(string(now.state)) {
			return now, d.token.check(*a.cluster)
		}
	case clusterAnother:
		d.another, d.anotherDeleting = a.uid, a.deleting()
		return clusterNow{another: d.another}, nil
	case clusterNoUID:
		return clusterNow{}, errors.New("the cluster read returned no UID, so the recorded UID can't be confirmed. Plan again before deleting it")
	}
	return now, nil
}

func (d *clusterDelete) reportAnother(ctx context.Context) {
	if d.another != "" {
		anotherObject{kind: nameCluster, id: d.h.id, held: d.h.uid, now: d.another, deleting: d.anotherDeleting}.report(ctx, d.diags)
	}
}

func (d *clusterDelete) preread(ctx context.Context) deleteNext {
	now, err := d.readThroughOutage(ctx)
	switch {
	case reportReplacementTokenRefusal(d.diags, err):
		return deleteNextStop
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
	case d.waitOnly:
		d.diags.AddError("The cluster is no longer deleting",
			"Nothing was sent, and the row stays in state. Run `terraform plan` to check the cluster again. "+
				"To remove it without creating a replacement, run `terraform destroy`.")
		return deleteNextStop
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

// afterRefusal adds what the platform said to an earlier delete to an error that
// ended the destroy later.
func (d *clusterDelete) afterRefusal(ctx context.Context, later diag.Diagnostics) {
	if d.refused.HTTP == nil {
		if deleteCutOff(ctx) {
			d.diags.Append(explained(later, "The platform didn't answer the delete request before the run stopped. The cluster may still be deleting. "+deleteCommandAdvice)...)
			return
		}
		d.diags.Append(later...)
		return
	}
	said := ""
	if deleteCutOff(ctx) {
		said = "The platform didn't answer the last delete request before this apply stopped, so the request may already have taken effect. " + deleteCommandAdvice + "\n\n"
	}
	d.diags.Append(explained(later, said+d.earlierRefusal())...)
}

func (d *clusterDelete) earlierRefusal() string {
	var refused diag.Diagnostics
	addAPIError(&refused, opDeleteCluster, d.refused.HTTP, d.refused.Body, nil)
	var said string
	for _, r := range refused {
		said += "An earlier delete was refused. " + r.Detail()
	}
	return said
}

func (d *clusterDelete) send(ctx context.Context) deleteNext {
	answer, sendErr := managedDelete(ctx, func(ctx context.Context) (behavior.Response, error) {
		return d.r.meta.clusterScope().Client.DeleteCluster(ctx, d.h.target.region, d.h.target.project, d.h.id)
	})
	if errors.Is(sendErr, errDeleteUnderWay) {
		return deleteNextWait
	}
	if errors.Is(sendErr, errDeleteTargetGone) {
		return deleteNextStop
	}
	resp, raw, err := sdkHTTPResult(answer, sendErr)
	status := statusOf(resp)
	if next, decided := d.confirmUnanswered(ctx, resp, raw, err); decided {
		return next
	}
	switch {
	case err != nil:
		var later diag.Diagnostics
		if reportDeleteAnswer(ctx, &later, nameCluster, err, func() {
			if !reportReplacementTokenRefusal(&later, err) {
				addAPIError(&later, opDeleteCluster, nil, nil, err)
			}
			d.afterRefusal(ctx, later)
		}) {
			if deleteCutOff(ctx) && d.refused.HTTP != nil {
				later = explained(later, d.earlierRefusal())
			}
			d.diags.Append(later...)
		}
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
	case settled:
		detail := fmt.Sprintf("The platform didn't say whether it "+
			"took the delete, and the cluster still reads `%s` under the UID this state holds. %s%s",
			current.state, outageSummary(ctx, nameCluster), deleteCommandAdvice)
		if err == nil {
			err = k0rdent.CheckResponse(answer, raw)
		}
		addAdvisedError(d.diags, summaryClusterNotDeleted, detail, err)
		return deleteNextStop, true
	}
	return deleteNextStop, false
}

func (d *clusterDelete) afterConflict(ctx context.Context) deleteNext {
	current, err := d.readThroughOutage(ctx)
	if err != nil {
		reportDeleteOutcome(ctx, d.diags, nameCluster, err, func() {
			if reportReplacementTokenRefusal(d.diags, err) {
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
				addWaitError(d.diags, "Could not read the cluster after the platform refused to delete it", err)
				return
			}
			var later diag.Diagnostics
			addWaitError(&later, summaryClusterNotDeleted, err)
			d.afterRefusal(ctx, later)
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
		if !d.mayAskAgain(ctx) {
			d.reportRefused(ctx)
			return deleteNextStop
		}
	case deleteGivesUp:
		d.reportRefused(ctx)
		return deleteNextStop
	case deleteCancelsFirst:
		if !d.cancelOperation(ctx, current) {
			return deleteNextStop
		}
		d.cancelled = true
		d.asked++
	case deleteAwaitsOperation:
		if !d.awaitOperation(ctx, current) {
			return deleteNextStop
		}
		d.waits++
	default:
		unknown := unknownStateError(nameCluster, string(current.state))
		reportDeleteOutcome(ctx, d.diags, nameCluster, unknown, func() {
			addWaitError(d.diags, summaryClusterNotDeleted, unknown)
		})
		return deleteNextStop
	}
	return deleteNextAsk
}

// mayAskAgain counts a refused delete. A refusal that clears by itself is waited
// out, and any other one gets a limited number of tries.
func (d *clusterDelete) mayAskAgain(ctx context.Context) bool {
	if !refusalClears(d.refused.HTTP, d.refused.Body) {
		d.asked++
		return d.asked+d.unanswered(ctx) < maxDeleteAsks
	}
	if pauseRefusedDelete(ctx, d.r.meta.Wait, d.waits, d.refused.HTTP) != nil {
		return false
	}
	d.waits++
	return true
}

// unanswered counts the deletes that went out under a held UID without an answer.
// The platform may have counted them, so a refusal after them gets fewer tries.
func (d *clusterDelete) unanswered(ctx context.Context) int {
	seen, ok := ctx.Value(deleteAnswersKey{}).(*deleteAnswers)
	if !ok || d.h.uid == "" {
		return 0
	}
	return seen.unanswered()
}

const summaryClusterNotDeleted = "Could not delete the cluster"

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
