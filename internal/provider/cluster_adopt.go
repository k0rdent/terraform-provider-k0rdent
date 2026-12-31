package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// adoptOnlyPlanKey marks an `adopt_only` create with the target cluster's
// import ID, or "" if the ID is unknown. Terraform also passes the replacement
// plan's private data to the delete phase. The marker lets that phase remove
// the tainted row without deleting the cluster.
var adoptOnlyPlanKey = privateKey[string]{"adopt_only_plan", "the plan of `adopt_only`"}

// emptyRow recognizes a row saved by `adopt_only` without a cluster. Since
// v0.1.0 lacked `adopt_only`, a missing UID alone can't identify an empty row.
func emptyRow(ctx context.Context, row clusterModel, private privateState) bool {
	return row.AdoptOnly.ValueBool() && row.UID.ValueString() == "" && heldUID(ctx, private) == "" && !explicitImport(ctx, private)
}

// planOverEmptyRow plans a replacement so the provider looks up the cluster as
// it would for a new resource. Only a plan with `-refresh=false` retains the
// empty row. The delete phase doesn't receive the row's private data, so the
// plan records that the row lacked a UID.
func planOverEmptyRow(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	if req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return false
	}
	row := decodeModel[clusterModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() || !emptyRow(ctx, row, req.Private) {
		return resp.Diagnostics.HasError()
	}
	uid := path.Root("uid")
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, uid, types.StringUnknown())...)
	resp.Diagnostics.Append(noUIDKey.set(ctx, resp.Private, true)...)
	resp.RequiresReplace = append(resp.RequiresReplace, uid)
	return true
}

// deletePlannedKey identifies the walk that planned the delete. With
// create_before_destroy, Terraform replans the delete immediately before
// executing it during apply. Other deletes keep the original plan.
var deletePlannedKey = privateKey[string]{"delete_planned", "the plan of the delete"}

func markDeletePlan(ctx context.Context, meta *Meta, resp *resource.ModifyPlanResponse) {
	if meta != nil {
		resp.Diagnostics.Append(deletePlannedKey.set(ctx, resp.Private, meta.adoptions.thisWalk())...)
	}
}

// planAdoptOnly plans what an `adopt_only` apply records. It reports false for
// every other plan.
func (r *clusterResource) planAdoptOnly(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	var adopt types.Bool
	at := path.Root(adoptOnlyAttribute)
	if resp.Plan.Raw.IsNull() {
		markDeletePlan(ctx, r.meta, resp)
	} else {
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, at, &adopt)...)
	}
	if adopt.IsUnknown() {
		resp.Diagnostics.AddAttributeError(at, "`adopt_only` has to be known when Terraform plans",
			"The plan can't tell whether this apply may change the cluster, or only record it. Set `adopt_only` to a value that doesn't depend on another resource.")
	}
	if !adopt.ValueBool() {
		resp.Diagnostics.Append(adoptOnlyPlanKey.clear(ctx, resp.Private)...)
		return resp.Diagnostics.HasError()
	}
	modifyScopePlan(ctx, r.meta, req, resp)
	r.planSetAside(ctx, req, resp)
	planOneAddress(ctx, req, resp, r.meta, projectScoped(clusterResourceSuffix))
	if resp.Diagnostics.HasError() {
		return true
	}
	if req.State.Raw.IsNull() {
		r.planAdoption(ctx, req, resp)
		return true
	}
	planAdoptedCluster(req, resp)
	planAdoptOnlyReplacement(ctx, req, resp)
	if priorState(ctx, req.State) == failedState {
		resp.Diagnostics.AddWarning("Adopt-only keeps a failed cluster", "This plan sends no create request. Recording the existing cluster does not repair it.")
	}
	return true
}

// planAdoption plans an `adopt_only` create and says what the apply will
// record. It only warns, because `terraform destroy` makes this plan first.
func (r *clusterResource) planAdoption(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	target, id, known := plannedTarget(ctx, r.meta, resp.Plan)
	mark := ""
	if known {
		mark = scopedImportID(target)(id)
	}
	resp.Diagnostics.Append(adoptOnlyPlanKey.set(ctx, resp.Private, mark)...)
	if !known {
		warnLateCreateID(ctx, nameCluster, req, resp)
		return
	}
	a := readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
	at := path.Root("id")
	switch a.kind {
	case clusterUnreadable:
		resp.Diagnostics.AddAttributeWarning(at, fmt.Sprintf("Could not read cluster %q", id), redactDiagnosticText(fmt.Sprintf(
			"The apply reads it again, and fails if it still can't. The error: %s", a.readError())))
	case clusterGone:
		resp.Diagnostics.AddAttributeWarning(at, fmt.Sprintf("There is no cluster %q", id),
			"With `adopt_only`, the apply creates none. It records an empty row, which the next refresh drops.")
	default:
		r.planFoundCluster(ctx, req, resp, a)
	}
}

func (r *clusterResource) planFoundCluster(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, a clusterAnswer) {
	id, _ := knownPlanString(ctx, resp.Plan, "id")
	at := path.Root("id")
	key, known := plannedKey(createsFrom(ctx, r.meta, req), req.Config, id, false, true, &resp.Diagnostics)
	key.adoptOnly = true
	if !known {
		resp.Diagnostics.AddAttributeWarning(at, fmt.Sprintf("Cluster %q exists", id),
			"The plan doesn't know `create_token` or `adopt_uid` yet. The apply records the cluster if one of them shows that it's this configuration's, and an empty row otherwise. It sends nothing.")
		return
	}
	live := a.lookup()
	if key.proves(id, live) == "" && !r.meta.plannedIDs.holds(a.uid) {
		_, cannot := key.provenance(nameCluster, id, live)
		resp.Diagnostics.AddAttributeWarning(at, fmt.Sprintf("Nothing shows that cluster %q is this configuration's", id), redactDiagnosticText(fmt.Sprintf(
			"The platform reports it as `%s`, and %s. If this state holds it tainted, the apply keeps that row and clears the taint. "+
				"Otherwise it records an empty row. It sends nothing.\n\n%s", live.state, cannot, notOursAdvice(nameCluster, key, live))))
		return
	}
	order := ""
	if key.proves(id, live) == "" {
		order = "With `create_before_destroy`, that also needs `create_token` or `adopt_uid`, or it records an empty row. "
	}
	resp.Diagnostics.AddAttributeWarning(at, fmt.Sprintf("The apply only records cluster %q", id), redactDiagnosticText(fmt.Sprintf(
		"With `adopt_only`, it sends nothing. The platform reports the cluster as `%s`, with the UID %s. "+order, live.state, a.uid)+movedAdviceOr(nameCluster, key.from.needsStateRM(a.uid), ownClusterAdvice)))
	r.warnOpenChanges(ctx, req, resp, a)
}

// warnOpenChanges names the settings that an `adopt_only` create records as
// configured, though the cluster has other values.
func (r *clusterResource) warnOpenChanges(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, a clusterAnswer) {
	plan := decodeModel[clusterModel](ctx, resp.Plan.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// Defer diagnostics about invalid cluster data until apply.
	live, _ := clusterObservationStateFrom(ctx, *a.cluster, plan, r.meta.defaultTags())
	observed := tfsdk.State{Schema: resp.Plan.Schema, Raw: resp.Plan.Raw}
	var configured, planned, now map[string]tftypes.Value
	if observed.Set(ctx, &live).HasError() || req.Config.Raw.As(&configured) != nil || resp.Plan.Raw.As(&planned) != nil || observed.Raw.As(&now) != nil {
		return
	}
	for _, name := range adoptInputs {
		if !configured[name].IsNull() && !resumeValuesMatch(planned[name], now[name]) {
			warnAdoptOnlySkips(&resp.Diagnostics, name)
		}
	}
}

func warnAdoptOnlySkips(diags *diag.Diagnostics, name string) {
	diags.AddAttributeWarning(path.Root(name), fmt.Sprintf("Adopt-only doesn't send `%s`", name),
		fmt.Sprintf("The cluster's `%s` differs from the configuration. This run leaves the cluster as it is. Set `adopt_only = false` to apply the change.", name))
}

// planAdoptOnlyReplacement plans an update for a change that would normally
// require replacement. The plan only warns because `terraform destroy` runs
// this plan first. Apply rejects the update. Planning a replacement could
// delete the existing cluster because the delete phase of
// create_before_destroy doesn't receive the `adopt_only` setting.
func planAdoptOnlyReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	replacing, known := adoptOnlyReplacements(ctx, req, resp)
	if !known {
		resp.Diagnostics.AddError("The replacement guard could not read this resource's schema",
			"The plan was refused because the provider cannot tell whether it replaces this cluster.")
	}
	resp.RequiresReplace = nil
	for _, change := range replacing {
		resp.Diagnostics.AddAttributeWarning(change.path, adoptOnlyCannotReplace, change.underAdoptOnly(ctx, req.State,
			"The apply fails if that's still so. It sends nothing, and the row stays. `terraform destroy` deletes the cluster that this state holds."))
	}
}

const adoptOnlyCannotReplace = "`adopt_only` can't replace a cluster"

func (c plannedReplacement) underAdoptOnly(ctx context.Context, state tfsdk.State, outcome string) string {
	var id types.String
	state.GetAttribute(ctx, path.Root("id"), &id)
	return fmt.Sprintf("`%s` goes from %s to %s, which needs another cluster. This state holds cluster %q, and with `adopt_only = true` nothing is created or deleted. %s\n\n"+
		"Put `%s` back to its current value. To replace the cluster on purpose, set `adopt_only = false`.",
		c.path, describeValue(c.from), describeValue(c.to), id.ValueString(), outcome, c.path)
}

// adoptOnlyReplacements lists changes that normally require cluster
// replacement. With `adopt_only` enabled, the cluster's plan modifiers
// suppress those replacement requests.
func adoptOnlyReplacements(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) ([]plannedReplacement, bool) {
	var configured map[string]tftypes.Value
	if req.Config.Raw.As(&configured) != nil {
		return nil, false
	}
	configured = maps.Clone(configured) // As returns the map of the request itself.
	configured[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, false)
	req.Config.Raw = tftypes.NewValue(req.Config.Raw.Type(), configured)
	return plannedReplacements(ctx, req, resp)
}

// unlessAdoptOnly disables a cluster replacement rule when `adopt_only` is
// enabled. See planAdoptOnlyReplacement.
func unlessAdoptOnly(ctx context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
	resp.RequiresReplace = !isAdoptOnly(ctx, req.Config)
}

func clusterIDAttribute() schema.StringAttribute {
	const rule = "another ID replaces the cluster, except with `adopt_only`"
	id := hardwareIDAttribute("Cluster")
	id.PlanModifiers = []planmodifier.String{stringplanmodifier.RequiresReplaceIf(unlessAdoptOnly, rule, rule)}
	return id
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
			warnAdoptOnlySkips(&resp.Diagnostics, name)
			if observed.IsNull() {
				continue // Terraform accepts no unset value where the configuration has one.
			}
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
