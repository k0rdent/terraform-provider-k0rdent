package provider

import (
	"context"
	"maps"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func (t stateTable) settles(state string) bool {
	switch t.states[state].verdict {
	case settled, settledOnceReady:
		return true
	}
	return false
}

// Only for a resource whose update ends in settledRead, which makes the planned state certain.
func planSettledState(ctx context.Context, table stateTable, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	var prior types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root(nameState), &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned := types.StringUnknown()
	if !prior.IsNull() && !prior.IsUnknown() && table.settles(prior.ValueString()) {
		planned = prior
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), planned)...)
}

func settledRead[M any](ctx context.Context, planned types.String, table stateTable,
	read func(context.Context) (M, types.String, bool, diag.Diagnostics),
	wait func(context.Context) error) (M, bool, diag.Diagnostics, error) {
	for {
		m, got, found, diags := read(ctx)
		if diags.HasError() || !found || planned.IsUnknown() || planned.IsNull() {
			return m, found, diags, nil
		}
		if got.IsNull() || got.IsUnknown() || got.Equal(planned) || table.settles(got.ValueString()) {
			return m, found, diags, nil
		}
		if err := wait(ctx); err != nil {
			return m, found, diags, err
		}
	}
}

func planNoChangeOverUnreadAttributes(req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || req.Config.Raw.IsNull() || sameButOptIn(resp.Plan.Raw, req.State.Raw) {
		return
	}
	var planned, prior, configured map[string]tftypes.Value
	if resp.Plan.Raw.As(&planned) != nil || req.State.Raw.As(&prior) != nil || req.Config.Raw.As(&configured) != nil {
		return
	}
	for name, v := range planned {
		if name == allowReplaceAttribute || v.Equal(prior[name]) {
			continue
		}
		if v.IsKnown() || !configured[name].IsNull() {
			return
		}
	}
	kept := maps.Clone(prior)
	if optIn, guarded := planned[allowReplaceAttribute]; guarded {
		kept[allowReplaceAttribute] = optIn
	}
	resp.Plan.Raw = tftypes.NewValue(req.State.Raw.Type(), kept)
}

// Preserve the plan only after a successful apply. A later Read will expose
// concurrent edits. Failed writes must keep their actual recovery state.
func preservePlannedValues(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State, diags *diag.Diagnostics) {
	if diags.HasError() || state.Raw.IsNull() || plan.Raw.IsNull() {
		return
	}
	const summary = "Could not record the result of the change"
	var planned, observed map[string]tftypes.Value
	if plan.Raw.As(&planned) != nil || state.Raw.As(&observed) != nil {
		diags.AddError(summary, "Expected a resource object in the plan and the response.")
		return
	}
	observed = maps.Clone(observed)
	for name, value := range planned {
		if !value.IsKnown() || value.Equal(observed[name]) {
			continue
		}
		var next tftypes.Value
		var err error
		if name == nameSSHAccess && !value.IsFullyKnown() {
			next, err = plannedSSHAccess(ctx, plan, state, diags)
		} else {
			next, err = appliedPlanValue(name, value, observed[name])
		}
		if err != nil {
			diags.AddAttributeError(path.Root(name), summary, "The response did not resolve the unknown values in the plan.")
			return
		}
		observed[name] = next
	}
	if !diags.HasError() {
		diags.Append(state.Set(ctx, tftypes.NewValue(plan.Raw.Type(), observed))...)
	}
}

func appliedPlanValue(name string, planned, observed tftypes.Value) (tftypes.Value, error) {
	// A missing generated identity or lifecycle state comes from the verified response.
	switch {
	case planned.IsNull() && (name == "id" || name == "uid" || name == nameState):
		return observed, nil
	case planned.IsFullyKnown():
		return planned, nil
	default:
		return fillUnknown(planned, observed)
	}
}

// Synchronous metadata writes cannot start an update workflow. An updating
// observation belongs to another writer. Keep other lifecycle checks intact.
func (t stateTable) afterMetadata() stateTable {
	t.states = maps.Clone(t.states)
	t.states[updatingState] = stateRule{verdict: settled}
	return t
}
