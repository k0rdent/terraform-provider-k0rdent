package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
)

type createRecording struct {
	plan    tfsdk.Plan
	state   *tfsdk.State
	private privateWriter
	diags   *diag.Diagnostics
	taken   *takeovers

	// submittedPlan includes defaults sent when creating an object. Earlier
	// creates may have used different settings.
	submittedPlan *tfsdk.Plan
}

func createRecordingOf(meta *Meta, req resource.CreateRequest, resp *resource.CreateResponse) createRecording {
	return createRecording{plan: req.Plan, state: &resp.State, private: resp.Private, diags: &resp.Diagnostics, taken: meta.takeovers}
}

func saveCreatedState[M scopedModel](ctx context.Context, got M, state *tfsdk.State, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(state.Set(ctx, &got)...)
	diags.Append(recordUID(ctx, private, got.scoped().uid)...)
}
