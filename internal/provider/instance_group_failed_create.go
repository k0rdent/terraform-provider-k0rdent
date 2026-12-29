package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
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
