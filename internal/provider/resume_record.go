package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func (p resumable[M]) recordFinished(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse, got M) string {
	fresh := tfsdk.State{Schema: req.Plan.Schema, Raw: tftypes.NewValue(req.Plan.Raw.Type(), nil)}
	resp.Diagnostics.Append(fresh.Set(ctx, &got)...)
	if resp.Diagnostics.HasError() {
		return ""
	}
	// fillUnknown keeps known plan values even when the final read disagrees.
	if changed := p.changedResumeAttribute(ctx, req.Plan, fresh, &resp.Diagnostics); changed != "" {
		resp.Diagnostics.Append(resp.State.Set(ctx, &got)...)
		if resp.Diagnostics.HasError() {
			return ""
		}
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		return changed
	}
	if resp.Diagnostics.HasError() {
		return ""
	}
	out, err := fillUnknown(req.Plan.Raw, fresh.Raw)
	if err != nil {
		resp.Diagnostics.AddError("Could not record the finished create", err.Error())
		return ""
	}
	var finished M
	resp.Diagnostics.Append(tfsdk.State{Schema: req.Plan.Schema, Raw: out}.Get(ctx, &finished)...)
	if resp.Diagnostics.HasError() {
		return ""
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &finished)...)
	if !resp.Diagnostics.HasError() {
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
	return ""
}

func (p resumable[M]) changedResumeAttribute(ctx context.Context, plan tfsdk.Plan, fresh tfsdk.State, diags *diag.Diagnostics) string {
	if resumeLinkChanged(ctx, plan, fresh, diags, nameSelfLink) {
		return nameSelfLink
	}
	if p.kind == instanceGroupKind && resumeLinkChanged(ctx, plan, fresh, diags, resolvedClusterType) {
		return resolvedClusterType
	}
	if p.kind == nameCluster {
		if changed := changedClusterField(plan.Raw, fresh.Raw, diags); changed != "" {
			return changed
		}
	}
	if resumeTagsChanged(ctx, p.kind, plan, fresh, diags) {
		return tagsAllAttribute
	}
	return ""
}

// A wait can discover edits made after planning. Compare known fields
// before filling in computed values such as a new pool's labels and taints.
func changedClusterField(plan, fresh tftypes.Value, diags *diag.Diagnostics) string {
	var planned, observed map[string]tftypes.Value
	if plan.As(&planned) != nil || fresh.As(&observed) != nil {
		diags.AddError("Could not compare the cluster after recovery", "The planned or confirmed cluster could not be read. Plan again.")
		return ""
	}
	for _, name := range []string{nameDisplayName, nameDescription, nameStorageCeiling, nameNodePool, nameSecurityGroups, nameClusterType} {
		if !resumeValuesMatch(planned[name], observed[name]) {
			return name
		}
	}
	return ""
}

func resumeLinkChanged(ctx context.Context, plan tfsdk.Plan, fresh tfsdk.State, diags *diag.Diagnostics, name string) bool {
	if _, ok := plan.Schema.GetAttributes()[name]; !ok {
		return false
	}
	at := path.Root(name)
	var planned, actual types.String
	diags.Append(plan.GetAttribute(ctx, at, &planned)...)
	if diags.HasError() || planned.IsNull() || planned.IsUnknown() || planned.ValueString() == "" {
		return false
	}
	diags.Append(fresh.GetAttribute(ctx, at, &actual)...)
	return !diags.HasError() && !planned.Equal(actual)
}
