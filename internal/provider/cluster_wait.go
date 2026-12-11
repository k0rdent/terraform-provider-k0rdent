package provider

import (
	"context"
	"errors"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func (r *clusterResource) waitForCluster(ctx context.Context, h heldCluster, what string, read stateRead[cluster.Observation]) error {
	events := &eventFollower{r: r, target: h.target, id: h.id}
	var failed bool
	var execution, reason string
	err := clusterReadStates.awaitSettled(ctx, r.meta.Wait, what, func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		body, resp, raw, err := read(ctx)
		if body != nil {
			failed = body.State != nil && *body.State == k0rdent.ClusterStateFailed
			execution, reason = executionOf(body), reasonString(body.StateReason)
		}
		events.poll(ctx)
		return body, resp, raw, err
	})
	err = r.explainWait(ctx, h.target, h.id, err, failed, execution, events)
	if failed && (refusedByPlatform(err) || failedWhenStopped(err)) {
		return failedClusterWait{error: err, reason: reason}
	}
	return err
}

func (r *clusterResource) waitForDeleted(ctx context.Context, h heldCluster) error {
	events := &eventFollower{r: r, target: h.target, id: h.id}
	var failed bool
	var execution string
	err := clusterReadStates.awaitDeleted(ctx, r.meta.Wait, "the cluster to finish deleting", func(ctx context.Context) (*cluster.Observation, *http.Response, []byte, error) {
		a := h.get(ctx)
		switch a.kind {
		case clusterAnother:
			return nil, a.response, a.raw, errHeldClusterGone
		case clusterNoUID:
			return nil, a.response, a.raw, errors.New("the cluster delete read returned no UID, so the recorded UID can't be confirmed")
		case clusterSame, clusterUnbound:
			failed = a.cluster.State != nil && *a.cluster.State == k0rdent.ClusterStateFailed
			execution = executionOf(a.cluster)
		}
		events.poll(ctx)
		return a.cluster, a.response, a.raw, a.transport
	})
	return r.explainWait(ctx, h.target, h.id, err, failed, execution, events)
}

func (r *clusterResource) explainWait(ctx context.Context, target clusterTarget, id string, err error, failed bool, execution string, events *eventFollower) error {
	switch {
	case err == nil:
		return nil
	case failed:
		err = r.explainFailure(ctx, target, id, err)
	case errors.Is(err, errWaitTimeout):
		err = events.explainTimeout(err)
	default:
		return err
	}
	return namesExecution(err, execution)
}

var errHeldClusterGone = errors.New("the held cluster is gone")
