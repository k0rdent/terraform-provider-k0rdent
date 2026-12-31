package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
)

// groupCreate records an instance group create that state hasn't seen finish.
// The group reports the create execution until another operation starts. Even
// a failed delete has its own execution. If the failed group still reports the
// recorded execution, the provider attributes the failure to creation.
type groupCreate struct {
	UID       string `json:"uid"`
	Execution string `json:"execution"`
	Failed    bool   `json:"failed,omitempty"`
}

var groupCreateKey = privateKey[groupCreate]{"group_create", "the instance group's unfinished create"}

func (r *instanceGroupResource) groupCreateBoundsRefusals(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) (found diag.Diagnostics) {
	poolBoundsPlan{meta: r.meta, plan: plan, config: config, countAttr: "size"}.checkCreatePoolCounts(ctx,
		" Set valid pool sizes and run `terraform plan` again, or run `terraform destroy` to remove the existing group.", &found)
	return found
}

// A refused automatic replacement becomes an update, so destroy can plan
// and `create_before_destroy` can't set aside the failed resource instance.
func (r *instanceGroupResource) keepsRefusedGroupCreate(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || priorState(ctx, req.State) != failedState {
		return false
	}
	if replacements, known := plannedReplacements(ctx, req, resp); !known || len(replacements) != 0 {
		return false
	}
	found := r.groupCreateBoundsRefusals(ctx, resp.Plan, req.Config)
	if !found.HasError() {
		return false
	}
	refuseAtApply(ctx, instanceGroupKind, req, resp, found)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, failedCreateReplacementPath, types.StringUnknown())...)
	return true
}

func (r *instanceGroupResource) refusesFailedGroupEdit(ctx context.Context, req resource.UpdateRequest, diags *diag.Diagnostics) bool {
	made, _ := groupCreateKey.get(ctx, req.Private)
	if !made.Failed || priorState(ctx, req.State) != failedState {
		return false
	}
	found := r.groupCreateBoundsRefusals(ctx, req.Plan, req.Config)
	if !found.HasError() {
		return false
	}
	diags.Append(explained(found, "This apply sent nothing that changes the instance group.")...)
	return true
}

// failedIn reports whether the group is still at the create on record.
func (c groupCreate) failedIn(got instancegroup.Group) bool {
	return c.Execution != "" && uidOf(got.Uid) == c.UID && deref(got.ExecutionId) == c.Execution
}

func sameGroupFailure(ctx context.Context, private privateState, got instancegroup.Group) bool {
	made, _ := groupCreateKey.get(ctx, private)
	return made.failedIn(got)
}

// record saves a create that ended before the group was ready.
func (c groupCreate) record(ctx context.Context, resp *resource.CreateResponse) diag.Diagnostics {
	var state types.String
	diags := resp.State.GetAttribute(ctx, path.Root(nameState), &state)
	if diags.HasError() || c.UID == "" || c.Execution == "" || state.ValueString() == settledState {
		return diags
	}
	c.Failed = state.ValueString() == failedState
	diags.Append(groupCreateKey.set(ctx, resp.Private, c)...)
	return diags
}

// forgetReadyGroup ends the record once an update left the group ready.
func forgetReadyGroup(ctx context.Context, resp *resource.UpdateResponse) {
	var state types.String
	resp.Diagnostics.Append(resp.State.GetAttribute(ctx, path.Root(nameState), &state)...)
	if state.ValueString() == settledState {
		resp.Diagnostics.Append(groupCreateKey.clear(ctx, resp.Private)...)
	}
}

func refreshGroupCreate(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, got *instancegroup.Group) {
	made, known := groupCreateKey.get(ctx, req.Private)
	if !known || got == nil || uidOf(got.Uid) == "" {
		return
	}
	state := stateString(got.State)
	if state == settledState || uidOf(got.Uid) != made.UID {
		resp.Diagnostics.Append(groupCreateKey.clear(ctx, resp.Private)...)
		return
	}
	if failed := state == failedState && made.failedIn(*got); failed != made.Failed {
		made.Failed = failed
		resp.Diagnostics.Append(groupCreateKey.set(ctx, resp.Private, made)...)
	}
}
