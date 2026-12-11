package instancegroup

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// CreateInstanceGroup sends the request and decodes the group from the 201
// reply.
func (c Client) CreateInstanceGroup(ctx context.Context, region, project string, body k0rdent.InstanceGroupCreateRequest, editors ...k0rdent.RequestEditorFn) (behavior.Result[Group], error) {
	return behavior.Receive[Group](ctx, c.Policy, http.MethodPost, "createInstanceGroup", http.StatusCreated, func(attempt context.Context) (*http.Response, error) {
		return c.Wire.CreateInstanceGroup(attempt, region, project, body, editors...)
	})
}

// UpdateInstanceGroup sends the update and decodes the group from a 200 or 202
// reply.
func (c Client) UpdateInstanceGroup(ctx context.Context, region, project, id string, body k0rdent.InstanceGroupUpdateRequest, editors ...k0rdent.RequestEditorFn) (behavior.Result[Group], error) {
	return behavior.Receive[Group](ctx, c.Policy, http.MethodPatch, "updateInstanceGroup", http.StatusOK, func(attempt context.Context) (*http.Response, error) {
		return c.Wire.UpdateInstanceGroup(attempt, region, project, id, body, editors...)
	}, http.StatusAccepted)
}

// ScaleInstanceGroup sends the scale request and decodes the group from the 200
// reply.
func (c Client) ScaleInstanceGroup(ctx context.Context, region, project, id string, body k0rdent.InstanceGroupScaleRequest, editors ...k0rdent.RequestEditorFn) (behavior.Result[Group], error) {
	return behavior.Receive[Group](ctx, c.Policy, http.MethodPost, "scaleInstanceGroup", http.StatusOK, func(attempt context.Context) (*http.Response, error) {
		return c.Wire.ScaleInstanceGroup(attempt, region, project, id, body, editors...)
	})
}

// DeleteInstanceGroup sends the delete and returns the HTTP answer with any
// refusal error.
func (c Client) DeleteInstanceGroup(ctx context.Context, region, project, id string, editors ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, c.Policy, http.MethodDelete, "deleteInstanceGroup", func(attempt context.Context) (*http.Response, error) {
		return c.Wire.DeleteInstanceGroup(attempt, region, project, id, editors...)
	})
}
