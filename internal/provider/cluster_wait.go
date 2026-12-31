package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) waitForCreatedCluster(ctx context.Context, start clusterWaitStart, h heldCluster, observed *clusterCreateObservation) error {
	read := observed.read(h)
	if observed.createdHere && observed.sentCreate && !observed.lostReply && h.uid != "" {
		read = afterAcceptedWrite(r.meta.Wait, read)
	}
	if observed.createdHere || observed.sentCreate {
		ctx = createPollContext(ctx)
	}
	_, err := r.settleCluster(ctx, h, clusterSettlement{"the cluster to finish creating", read, clusterReadStates}, start)
	return err
}

func (r *clusterResource) waitForCluster(ctx context.Context, h heldCluster, what string, read stateRead[cluster.Observation]) error {
	return r.pollCluster(ctx, h, what, read, clusterReadStates)
}

func (r *clusterResource) pollCluster(ctx context.Context, h heldCluster, what string, read stateRead[cluster.Observation], states stateKind[cluster.Observation]) error {
	_, err := r.observeClusterSettlement(ctx, h, what, read, states)
	return err
}

func (r *clusterResource) observeClusterSettlement(ctx context.Context, h heldCluster, what string, read stateRead[cluster.Observation], states stateKind[cluster.Observation]) (*cluster.Observation, error) {
	return r.settleCluster(ctx, h, clusterSettlement{what, read, states}, clusterWaitStart{})
}

// clusterWaitStart supplies the observation and budget a wait starts from.
// answered is the verified create response or read whose failure a wait
// stopped before its first read still reports. budget bounds the failure's
// event lookup by the operation's timeout and cancellation. reserved marks
// a create wait that ends at the reserve keptFillReserve holds back. wholeWindow
// marks the extra wait for an undated failure's recovery window.
type clusterWaitStart struct {
	answered *cluster.Observation
	budget   context.Context
	reserved bool

	wholeWindow bool
}

func (o *clusterCreateObservation) waitStart(budget context.Context, keep bool) clusterWaitStart {
	_, bounded := budget.Deadline()
	return clusterWaitStart{answered: o.lifecycle, budget: budget, reserved: keep && bounded}
}

type clusterSettlement struct {
	what   string
	read   stateRead[cluster.Observation]
	states stateKind[cluster.Observation]
}

func (r *clusterResource) settleCluster(ctx context.Context, h heldCluster, wait clusterSettlement, start clusterWaitStart) (*cluster.Observation, error) {
	events := &eventFollower{r: r, target: h.target, id: h.id, budget: start.budget}
	var failed, undated bool
	var execution, reason string
	cfg := r.meta.Wait
	if start.wholeWindow {
		cfg.Interval = min(cfg.pollInterval(), undatedFailurePoll)
	}
	observation, err := wait.states.awaitObservation(ctx, cfg, wait.what, func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		body, resp, raw, err := wait.read(ctx)
		if body != nil {
			failed = body.State != nil && *body.State == k0rdent.ClusterStateFailed
			undated = failed && behavior.LocalFailureTime(body.FailedAt(), resp).IsZero()
			execution, reason = executionOf(body), reasonString(body.StateReason)
		}
		events.poll(ctx)
		return body, resp, raw, err
	})
	if start.reserved {
		err = withReserve(err)
	}
	if a := start.answered; a != nil {
		if shown := wait.states.failureIn(*a); shown.appliesTo(err) {
			err, failed = shown.carriedInto(err), a.State != nil && *a.State == k0rdent.ClusterStateFailed
			execution, reason = executionOf(a), reasonString(a.StateReason)
			undated = failed // No read of this wait answered, so none showed the failure's age.
		}
	}
	err = events.explainWait(ctx, err, failed, execution)
	if failed && (refusedByPlatform(err) || failedWhenStopped(err)) {
		return observation, failedClusterWait{error: err, reason: reason, undated: undated}
	}
	return observation, err
}

func (r *clusterResource) waitForDeleted(ctx context.Context, h heldCluster) error {
	events := &eventFollower{r: r, target: h.target, id: h.id}
	var failed bool
	var execution string
	err := clusterReadStates.awaitDeleted(ctx, r.meta.Wait, "the cluster to finish deleting", afterAcceptedWrite(r.meta.Wait, func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		a := h.get(ctx)
		switch a.kind {
		case clusterAnother:
			return nil, a.response, a.raw, anotherObject{kind: nameCluster, id: h.id,
				held: h.uid, now: a.uid, deleting: a.deleting()}
		case clusterNoUID:
			return nil, a.response, a.raw, errors.New("the cluster delete read returned no UID, so the recorded UID can't be confirmed")
		case clusterSame, clusterUnbound:
			failed = a.cluster.State != nil && *a.cluster.State == k0rdent.ClusterStateFailed
			execution = executionOf(a.cluster)
		}
		events.poll(ctx)
		return a.cluster, a.response, a.raw, a.transport
	}))
	return events.explainWait(ctx, err, failed, execution)
}

func (f *eventFollower) explainWait(ctx context.Context, err error, failed bool, execution string) error {
	switch {
	case err == nil:
		return nil
	case failed && f.budget != nil:
		err = f.r.explainFailureWithin(f.budget, f.target, f.id, err)
	case failed:
		err = f.r.explainFailure(ctx, f.target, f.id, err)
	case errors.Is(err, errWaitTimeout):
		err = f.explainTimeout(err)
	default:
		return err
	}
	return namesExecution(err, execution)
}
