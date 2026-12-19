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
}

// createRecordingOf is where a Create records the new object: its plan,
// and the response's state, private data and diagnostics.
func createRecordingOf(req resource.CreateRequest, resp *resource.CreateResponse) createRecording {
	return createRecording{plan: req.Plan, state: &resp.State, private: resp.Private, diags: &resp.Diagnostics}
}

func saveCreatedState[M scopedModel](ctx context.Context, got M, state *tfsdk.State, private privateWriter, diags *diag.Diagnostics) {
	diags.Append(state.Set(ctx, &got)...)
	diags.Append(recordUID(ctx, private, got.scoped().uid)...)
}
