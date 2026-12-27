package provider

import (
	"context"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func adoptCluster(ctx context.Context, c convergingCreate) (createOutcome, createdAs, diag.Diagnostics) {
	var diags diag.Diagnostics
	l := c.lookup(ctx, c.key.id)
	if l.failed() {
		addLookupError(&diags, c.kind, c.key.id, l)
		return createFailed, createdAs{}, diags
	}
	if !l.found {
		diags.AddError("No cluster to adopt", fmt.Sprintf("No cluster %q exists in the configured region and project. Nothing was created or recorded. "+
			"Follow the import guide to build a map keyed by cluster ID from `"+ResourceName(clusterDataSourceSuffix+"s")+"`. "+
			"Use that map for `for_each` in both the import and resource blocks.", c.key.id))
		return createFailed, createdAs{}, diags
	}
	if c.proof(c.key.id, l) == "" {
		c.addNotOurs(&diags, c.key.id, l, "was checked by an adopt-only apply", createAnswer{})
		return createFailed, createdAs{}, diags
	}
	if refuseAdoptionWithoutUID(&diags, nameCluster, l.uid) {
		return createFailed, createdAs{}, diags
	}
	diags.AddWarning(
		fmt.Sprintf("Found the existing %s", c.kind),
		fmt.Sprintf("The platform's %s %q has the exact `create_token` this configuration supplied. "+
			"No create request was sent. A second read checks its identity before import advice.",
			c.kind, c.key.id))
	return createDone, createdAs{id: c.key.id, uid: l.uid}, diags
}

func (r *clusterResource) checkAdoptOnly(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, config tfsdk.Config, diags *diag.Diagnostics) {
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return
	}
	if configuredToken.IsNull() {
		diags.AddAttributeError(path.Root(adoptOnlyAttribute), "Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns, or remove `adopt_only`. No lookup or create was sent.")
		return
	}
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok {
		return
	}
	a := (heldCluster{client: r.meta.Client, target: target, id: id}).get(ctx)
	if a.transport != nil {
		addAPIError(diags, "read the cluster before adopting it", nil, nil, a.transport)
		return
	}
	held := !state.Raw.IsNull()
	if !a.accepted() {
		if a.kind == clusterUnreadable {
			addAPIError(diags, "read the cluster before adopting it", a.response, a.raw, a.transport)
			return
		}
		if !held && a.kind == clusterGone {
			diags.AddAttributeError(path.Root("id"), "Adopt-only cannot create or replace a cluster",
				fmt.Sprintf("The platform returned 404 for cluster %q. Check the region, project and cluster ID. "+
					"Follow the import guide to build a map keyed by cluster ID from `%s`. "+
					"Use that map for `for_each` in both the import and resource blocks. No create or delete was sent.", id, ResourceName(clusterDataSourceSuffix+"s")))
			return
		}
		if held && a.kind == clusterGone {
			diags.AddAttributeError(path.Root("id"), fmt.Sprintf("The cluster %q is gone", id),
				fmt.Sprintf("This plan adopts cluster %q, which state holds, but the platform now answers 404 for "+
					"it. Nothing was recorded, created or deleted. Run `terraform plan` again: its refresh drops "+
					"the row, and the lookup plans no managed cluster.", id))
		}
		return
	}
	token := createTokenOf(presentMap(a.cluster.Tags))
	if configuredToken.IsUnknown() || matchesCreateToken(configuredToken.ValueString(), token) {
		return
	}
	found := existing{
		kind: nameCluster, resourceName: ResourceName(clusterResourceSuffix), target: target, id: id,
		state: stateString(a.cluster.State), tagged: true,
	}
	found.refuseAdopt(diags, token, held)
}

func (e existing) refuseAdopt(diags *diag.Diagnostics, token string, held bool) {
	provenance := "it carries no create token"
	if token != "" {
		provenance = "its create token differs"
	}
	imported := ""
	if held {
		imported = " This check ran after the import. A failed plan saves no managed row. A failed saved-plan " +
			"apply leaves the imported row for the old UID in state. With that row present, the next plain plan " +
			"leaves it in place and refuses the changed provenance, and `terraform destroy` refuses it too and " +
			"sends no delete or cancel."
	}
	diags.AddAttributeError(path.Root("id"),
		fmt.Sprintf("%s named %q has different provenance", aKind(e.kind), e.id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q as `%s`, and %s. `adopt_only = true` "+
			"requires an exact `create_token` match in the configured region and project, so it won't be "+
			"adopted. No create or delete was sent.%s To finish an interrupted run of this configuration, pass "+
			"the original `create_token`. Otherwise choose another `id`.", e.kind, e.id, e.state, provenance, imported)))
}

func (r *clusterResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	if !isAdoptOnly(ctx, req.Config) {
		return
	}
	var timeout types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &timeout)...)
	if resp.Diagnostics.HasError() || timeout.IsUnknown() || timeout.ValueString() == createTimeoutKeeps {
		return
	}
	resp.Diagnostics.AddAttributeError(path.Root(onCreateTimeoutAttribute), "Adopt-only requires keeping failed creates",
		"Set `on_create_timeout = \"keep\"` when `adopt_only = true`. Without keep, a failed create can leave the row tainted. "+
			"Terraform hides taint from the provider, so an adopt plan can tell Terraform to delete and create the cluster instead of adopting it.")
}

var adoptInputs = []string{
	nameClusterType, nameDescription, nameDisplayName, nameNodePool, nameSecurityGroups,
	nameSSHAccess, nameStorageCeiling, "tags",
}

func planAdoptedCluster(req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var prior, configured, planned map[string]tftypes.Value
	if req.State.Raw.As(&prior) != nil || req.Config.Raw.As(&configured) != nil || resp.Plan.Raw.As(&planned) != nil {
		resp.Diagnostics.AddError("The adopt plan couldn't read cluster state", "Plan again to refresh the cluster before adopting it.")
		return
	}
	for _, name := range adoptInputs {
		resp.RequiresReplace = slices.DeleteFunc(resp.RequiresReplace, path.Root(name).Equal)
		observed, input := prior[name], configured[name]
		if !input.IsNull() && !observed.Equal(input) {
			if observed.IsNull() {
				resp.Diagnostics.AddAttributeError(path.Root(name), "The adopt plan can't keep an unset platform value",
					fmt.Sprintf("The platform doesn't report `%s`. Terraform can't plan an unset value over this configured value. Omit `%s` for the adopt apply.", name, name))
				continue
			}
			resp.Diagnostics.AddAttributeWarning(path.Root(name), "Adopt-only keeps the platform value for "+name,
				fmt.Sprintf("This run keeps the platform value for `%s`. Set `adopt_only = false` to apply a change to the cluster.", name))
		}
		planned[name] = observed
	}
	if value := configured[nameSSHPublicKeysWO]; !value.IsNull() {
		resp.Diagnostics.AddAttributeWarning(path.Root(nameSSHPublicKeysWO), "Adopt-only ignores configured SSH keys",
			"This run doesn't change or compare `ssh_public_keys_wo`. Set `adopt_only = false` to apply a change to the cluster.")
	}
	for name, attribute := range resp.Plan.Schema.GetAttributes() {
		if attribute.IsComputed() && !attribute.IsOptional() {
			planned[name] = prior[name]
		}
	}
	resp.Plan.Raw = tftypes.NewValue(resp.Plan.Raw.Type(), planned)
}

func planUnconfiguredClusterMetadata(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	for name, zero := range map[string]any{
		nameDisplayName: types.StringNull(),
		nameDescription: types.StringNull(),
		"tags":          types.MapNull(types.StringType),
	} {
		p := path.Root(name)
		var value attr.Value
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, p, &value)...)
		if value != nil && value.IsNull() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p, zero)...)
		}
	}
}

// lookup is the answer in the terms of a create's proof.
func (a clusterAnswer) lookup() createLookup {
	if a.cluster == nil {
		return createLookup{}
	}
	return createLookup{
		found: true, bodyID: &a.cluster.Id, uid: a.uid,
		token: createTokenOf(presentMap(a.cluster.Tags)), state: stateString(a.cluster.State),
	}
}
