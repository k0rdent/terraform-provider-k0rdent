package provider

import (
	"context"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const resolvedClusterType = "cluster_type_resolved"

// Keep refreshed links only for a wait without edits. A missing link
// may first appear at settlement. An unknown input can turn a wait into
// an edit when Terraform resolves the final plan.
func planResumeWithLink(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, keep ...string) {
	before := resp.Plan
	planResume(ctx, req, resp, keep...)
	if resp.Diagnostics.HasError() || req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || len(resp.RequiresReplace) != 0 {
		return
	}
	if !resumeInputsKnown(req.Config.Raw) || !onlyResume(resp.Plan.Raw, req.State.Raw) {
		return
	}
	if priorState(ctx, req.State) != creatingState && !createUnsettled(ctx, req.Private) {
		return
	}
	restoreResumeLink(ctx, req, resp, before, nameSelfLink)
	if _, ok := before.Schema.GetAttributes()[resolvedClusterType]; ok {
		var uid types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("uid"), &uid)...)
		if !resp.Diagnostics.HasError() && uid.ValueString() != "" {
			restoreResumeLink(ctx, req, resp, before, resolvedClusterType)
		}
	}
}

func restoreResumeLink(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, before tfsdk.Plan, name string) {
	at := path.Root(name)
	var prior, planned types.String
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, at, &prior)...)
	resp.Diagnostics.Append(before.GetAttribute(ctx, at, &planned)...)
	if !resp.Diagnostics.HasError() && prior.ValueString() != "" && planned.Equal(prior) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, at, prior)...)
	}
}

func planResume(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, keep ...string) {
	prior := priorState(ctx, req.State)
	if createUnsettled(ctx, req.Private) {
		if prior == stateDeleting {
			planCreateTeardown(ctx, req, resp)
			return
		}
		planWaitOn(ctx, req, resp, prior, keep...)
		return
	}
	planWaitOn(ctx, req, resp, creatingState, keep...)
}

// Terraform runs this plan before a destroy too, and an error would stop the
// destroy that waits for this delete. An unknown `state` makes the plan an
// update, so the apply refuses instead. A replacement waits for the delete.
func planCreateTeardown(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || len(resp.RequiresReplace) != 0 {
		return
	}
	warnCreateTeardown(&resp.Diagnostics)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root(nameState), types.StringUnknown())...)
}

func warnCreateTeardown(diags *diag.Diagnostics) {
	diags.AddWarning(createTeardownSummary, "The platform reports `deleting`, so the create can't finish. "+
		"An apply fails without a write until the object is gone. "+createTeardownAdvice)
}

func refuseCreateTeardown(diags *diag.Diagnostics) {
	diags.AddError(createTeardownSummary, "The platform reports `deleting`, so the create can't finish. "+
		"Nothing was written. "+createTeardownAdvice)
}

const createTeardownSummary = "The unfinished create is being torn down"

const createTeardownAdvice = "To finish the delete, run `terraform destroy`. It waits for the delete that's already under way " +
	"and doesn't send another. To create the object again, run `terraform apply` after reading it answers 404."

// keptByResume reports an attribute a resume keeps from state: one every
// resume keeps, or one the resource asks to keep.
func keptByResume(name string, keep []string) bool {
	return keptThroughResume[name] || slices.Contains(keep, name)
}

func resumeComputedValue(name string, computed bool, value tftypes.Value, keep []string) bool {
	return computed && !keptByResume(name, keep) && value.IsKnown()
}

func planWaitOn(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, waitOn string, keep ...string) {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || priorState(ctx, req.State) != waitOn {
		return
	}
	var plan, config map[string]tftypes.Value
	if resp.Plan.Raw.As(&plan) != nil || req.Config.Raw.As(&config) != nil {
		return
	}
	// A copy: the map As fills shares the value's own.
	planned := make(map[string]tftypes.Value, len(plan))
	maps.Copy(planned, plan)
	for name, a := range resp.Plan.Schema.GetAttributes() {
		v, ok := planned[name]
		if !ok || !resumeComputedValue(name, a.IsComputed(), v, keep) {
			continue
		}
		if c, set := config[name]; set && !c.IsNull() {
			continue
		}
		if name == nameState || v.IsNull() || waitOn == creatingState || createUnsettled(ctx, req.Private) {
			planned[name] = tftypes.NewValue(v.Type(), tftypes.UnknownValue)
		}
	}
	resp.Plan.Raw = tftypes.NewValue(resp.Plan.Raw.Type(), planned)
}

const (
	onFailedAttribute        = "on_failed"
	onCreateTimeoutAttribute = "on_create_timeout"
)

// Not `on_destroy_busy`: an apply that changes it alone mustn't wait.
var providerOnly = map[string]bool{nameTimeouts: true, allowReplaceAttribute: true, onFailedAttribute: true,
	onCreateTimeoutAttribute: true}

// Timeouts and replacement permission only affect local decisions.
// The replacement guard still requires explicit permission.
func resumeInputsKnown(config tftypes.Value) bool {
	if config.IsFullyKnown() {
		return true
	}
	var fields map[string]tftypes.Value
	if !config.IsKnown() || config.As(&fields) != nil {
		return false
	}
	for name, field := range fields {
		if name != nameTimeouts && name != allowReplaceAttribute && !field.IsFullyKnown() {
			return false
		}
	}
	return true
}

func onlyResume(plan, state tftypes.Value) bool {
	return onlyResumeExcept(plan, state, "")
}

func onlyResumeExcept(plan, state tftypes.Value, except string) bool {
	var planned, prior map[string]tftypes.Value
	if plan.As(&planned) != nil || state.As(&prior) != nil {
		return false
	}
	for name, v := range planned {
		if !v.IsKnown() || providerOnly[name] || name == except {
			continue
		}
		if !resumeValuesMatch(v, prior[name]) {
			return false
		}
	}
	return true
}
