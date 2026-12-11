package cluster

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// CreateCluster creates a cluster and returns the created observation. It
// accepts only a 201 reply.
func (c Client) CreateCluster(ctx context.Context, region, project string, body k0rdent.ClusterCreateRequest) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodPost, "createCluster", http.StatusCreated, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.CreateCluster(ctx, region, project, body)
	})
}

// ScaleCluster applies a scale request and returns the updated cluster. It
// expects a 200 reply.
func (c Client) ScaleCluster(ctx context.Context, region, project, id string, body k0rdent.ClusterScaleRequest) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodPost, "scaleCluster", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ScaleCluster(ctx, region, project, id, body)
	})
}

// UpdateCluster patches a cluster and returns the updated cluster. It accepts
// the completed 200 reply and the accepted 202 reply that reports work still in
// progress.
func (c Client) UpdateCluster(ctx context.Context, region, project, id string, body k0rdent.ClusterUpdateRequest) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodPatch, "updateCluster", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.UpdateCluster(ctx, region, project, id, body)
	}, http.StatusAccepted)
}

// UpgradeCluster starts a cluster upgrade and returns the updated cluster. It
// expects a 200 reply.
func (c Client) UpgradeCluster(ctx context.Context, region, project, id string, body k0rdent.UpgradeClusterRequest) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodPost, "upgradeCluster", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.UpgradeCluster(ctx, region, project, id, body)
	})
}

// CancelCluster cancels an operation on a cluster and returns the updated
// cluster. It accepts both the 202 reply for a new cancellation and a 200 reply.
func (c Client) CancelCluster(ctx context.Context, region, project, id string, body k0rdent.CancelClusterRequest) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodPost, "cancelCluster", http.StatusAccepted, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.CancelCluster(ctx, region, project, id, body)
	}, http.StatusOK)
}

// DeleteCluster deletes a cluster and returns the raw response. It succeeds only
// on a 204 reply, and it returns the response together with any request error.
func (c Client) DeleteCluster(ctx context.Context, region, project, id string) (behavior.Response, error) {
	answer, err := behavior.Exchange(ctx, c.Policy, http.MethodDelete, "deleteCluster", func(ctx context.Context) (*http.Response, error) {
		return c.Wire.DeleteCluster(ctx, region, project, id)
	})
	if err != nil {
		return answer, err
	}
	return answer, behavior.ExpectStatus(answer, "deleteCluster", http.StatusNoContent)
}
