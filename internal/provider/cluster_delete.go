package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// start asks for the delete, or finds one already under way. It reports
// whether there is a delete to wait for.
func (d *clusterDelete) start(ctx context.Context) bool {
	h := d.h
	d.read = h.nowReader(d.observe)
	defer d.reportAnother()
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
	if a.accepted() {
		changed, err := receiptSuperseded(d.digest, receiptDigest(ownershipReceipt(&a.cluster.Tags)))
		if errors.Is(err, errMissingCreateReceipt) {
			err = (&objectPin{target: d.h.target, id: d.h.id, canAdoptOnly: true}).missingReceipt()
		}
		if changed || err != nil {
			d.superseded = changed
			return clusterNow{}, err
		}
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
	if d.superseded {
		d.diags.AddWarning("The replacement adopted the same cluster",
			fmt.Sprintf("Another address now holds %q with a different create receipt. The provider dropped this copy from state and sent no delete. Use a new cluster ID for create-before-destroy.", d.h.id))
	}
}

func (d *clusterDelete) preread(ctx context.Context) deleteNext {
	now, err := d.read(ctx)
	switch {
	case err != nil && (d.h.uid != "" || errors.Is(err, errMissingCreateReceipt)):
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
		if d.another != "" || d.gone || d.superseded {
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
	answer, sendErr := managedWrite(ctx, func(ctx context.Context) (behavior.Response, error) {
		return d.r.meta.clusterScope().Client.DeleteCluster(ctx, d.h.target.region, d.h.target.project, d.h.id)
	})
	if errors.Is(sendErr, errDeleteUnderWay) {
		return deleteNextWait
	}
	if errors.Is(sendErr, errDeleteTargetGone) {
		return deleteNextStop
	}
	if d.superseded {
		return deleteNextStop
	}
	if errors.Is(sendErr, errHandoffWait) {
		reportDeleteOutcome(ctx, d.diags, nameCluster, sendErr, func() {
			addAdvisedError(d.diags, summaryClusterNotDeleted, "The cluster stays in state. "+deleteCommandAdvice, sendErr)
		})
		return deleteNextStop
	}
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
		detail := fmt.Sprintf("The platform didn't say whether it "+
			"took the delete, %d times, and the cluster still reads `%s` under the UID this state holds. "+
			"Nothing more was sent. %s", maxDeleteAsks, current.state, deleteCommandAdvice)
		if err == nil {
			err = k0rdent.CheckResponse(answer, raw)
		}
		addAdvisedError(d.diags, summaryClusterNotDeleted, detail, err)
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

const maxDeleteAsks = 3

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
