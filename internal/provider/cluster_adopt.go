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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

func adoptCluster(ctx context.Context, c convergingCreate) (createOutcome, createdAs, diag.Diagnostics) {
	var diags diag.Diagnostics
	l := c.lookup(ctx, c.key.id)
	if l.failed() {
		addLookupError(&diags, c.kind, c.key.id, l)
		return createFailed, createdAs{}, diags
	}
	if !l.found {
		refuseAbsentAdopt(&diags, c.key.id)
		return createFailed, createdAs{}, diags
	}
	if c.proof(c.key.id, l) == "" {
		c.addNotOurs(&diags, c.key.id, l, "was checked by an adopt-only apply", createAnswer{})
		return createFailed, createdAs{}, diags
	}
	if refuseAdoptionWithoutUID(&diags, nameCluster, l.uid) {
		return createFailed, createdAs{}, diags
	}
	c.claims.remember(l.uid)
	diags.AddWarning(
		fmt.Sprintf("Adopting the existing %s", c.kind),
		fmt.Sprintf("The platform's %s %q has the exact `create_token` this configuration supplied. "+
			"No create request was sent. The apply records its UID and state without waiting.",
			c.kind, c.key.id))
	return createDone, createdAs{id: c.key.id, uid: l.uid}, diags
}

// adoptedCreate is the token-matched cluster that a no-state adopt plan read.
type adoptedCreate struct {
	target  clusterTarget
	id      string
	cluster cluster.Observation
}

func (r *clusterResource) checkAdoptOnly(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, config tfsdk.Config, diags *diag.Diagnostics) *adoptedCreate {
	configuredToken := configuredCreateToken(ctx, config, diags)
	if diags.HasError() {
		return nil
	}
	if configuredToken.IsNull() {
		diags.AddAttributeError(path.Root(adoptOnlyAttribute), "Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns, or remove `adopt_only`. No lookup or create was sent.")
		return nil
	}
	held := !state.Raw.IsNull()
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok || r.meta == nil || r.meta.Client == nil {
		if !held {
			refuseUnverifiedAdoptCreate(diags, "The cluster's `id`, `region` or `project` isn't known yet, so the plan can't read the cluster.")
		}
		return nil
	}
	a := (heldCluster{client: r.meta.Client, target: target, id: id}).get(ctx)
	if !adoptReadAccepted(diags, a, id, held) {
		return nil
	}
	token := createTokenOf(presentMap(a.cluster.Tags))
	if !configuredToken.IsUnknown() && !matchesCreateToken(configuredToken.ValueString(), token) {
		found := existing{
			kind: nameCluster, resourceName: ResourceName(clusterResourceSuffix), target: target, id: id,
			state: stateString(a.cluster.State), tagged: true,
		}
		found.refuseAdopt(diags, token, held)
		return nil
	}
	if held {
		return nil
	}
	return &adoptedCreate{target: target, id: id, cluster: *a.cluster}
}

func adoptReadAccepted(diags *diag.Diagnostics, a clusterAnswer, id string, held bool) bool {
	switch {
	case a.kind == clusterUnreadable:
		if !held {
			refuseUnverifiedAdoptCreate(diags, fmt.Sprintf("The plan's read of cluster %q failed.", id))
		}
		if a.transport != nil || !held {
			addAPIError(diags, "read the cluster before adopting it", a.response, a.raw, a.transport)
		}
		return false
	case a.kind == clusterGone && held:
		diags.AddAttributeError(path.Root("id"), fmt.Sprintf("The cluster %q is gone", id),
			fmt.Sprintf("This plan adopts cluster %q, which state holds, but the platform now answers 404 for "+
				"it. Nothing was recorded, created or deleted. Run `terraform plan` again: its refresh drops "+
				"the row, and the lookup plans no managed cluster.", id))
		return false
	case a.kind == clusterGone:
		refuseAbsentAdopt(diags, id)
		return false
	case !a.accepted():
		return false
	}
	return true
}

func refuseAbsentAdopt(diags *diag.Diagnostics, id string) {
	diags.AddError("No cluster to adopt", fmt.Sprintf("No cluster %q exists in the configured region and project. Nothing was created or recorded. "+
		"Use `"+ResourceName(clusterDataSourceSuffix+"s")+"` for the resource's `for_each` so absence plans no instance. See the recovery guide.", id))
}

const unverifiedAdoptCreateAdvice = "The plan can't compare the configuration with the platform, so it was refused. " +
	"Make `id`, `region` and `project` known at plan time, or plan again once the platform answers. " +
	"Don't remove `adopt_only` or set it to `false`. Without prior state that plan creates the cluster if it's " +
	"absent, and its apply refuses to record the cluster if the platform's values differ. Nothing was sent."

func refuseUnverifiedAdoptCreate(diags *diag.Diagnostics, reason string) {
	diags.AddAttributeError(path.Root(adoptOnlyAttribute), "Could not verify adopt-only inputs before create",
		redactDiagnosticText(reason+" "+unverifiedAdoptCreateAdvice))
}

// clusterCreateInputs are what a create plan compares with the cluster it
// would adopt. The rest are unknown in the plan, or the create records them
// from the plan.
func clusterCreateInputs() []string {
	return []string{
		nameClusterType, nameDescription, nameDisplayName, nameNodePool, nameSecurityGroups,
		nameSSHAccess, nameStorageCeilingGiB, "tags", tagsAllAttribute,
	}
}

// checkAdoptCreatePlan refuses an adopt-only plan without prior state whose
// planned inputs differ from what the create readback records for the
// token-matched cluster the plan read.
func (r *clusterResource) checkAdoptCreatePlan(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, diags *diag.Diagnostics) {
	if recorded, ok := r.adoptedCreateState(ctx, found, plan, true, diags); ok {
		newCreateDrift(nameCluster, true, plan).compare(diags, plan.Raw, recorded, clusterCreateInputs())
	}
}

// warnPlainCreateDrift warns when a plain create plan without prior state
// differs from the token-matched cluster the plan read. Its apply would adopt
// that cluster and refuse to record it. This plan can't tell a lost-state
// retry from a tainted row's replacement, so it only warns. It skips the SSH
// access read, which the plan doesn't otherwise send, so it doesn't compare
// `ssh_access`. The apply still does.
func (r *clusterResource) warnPlainCreateDrift(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, diags *diag.Diagnostics) {
	var unread diag.Diagnostics
	recorded, ok := r.adoptedCreateState(ctx, found, plan, false, &unread)
	if !ok || unread.HasError() {
		return
	}
	drift := newCreateDrift(nameCluster, false, plan)
	drift.planWarning = true
	drift.compare(diags, plan.Raw, recorded, slices.DeleteFunc(clusterCreateInputs(), func(name string) bool { return name == nameSSHAccess }))
}

// adoptedCreateState is the state the create readback would record for the
// token-matched cluster the plan read. readSSH reads its SSH access too.
func (r *clusterResource) adoptedCreateState(ctx context.Context, found adoptedCreate, plan tfsdk.Plan, readSSH bool, diags *diag.Diagnostics) (tftypes.Value, bool) {
	var planned clusterModel
	if d := plan.Get(ctx, &planned); d.HasError() {
		diags.Append(d...)
		return tftypes.Value{}, false
	}
	// The projection the create readback applies. Its warnings repeat at apply.
	got, d := clusterObservationStateFrom(ctx, found.cluster, planned, r.meta.defaultTags())
	if d.HasError() {
		refuseUnverifiedAdoptCreate(diags, fmt.Sprintf("The plan couldn't project cluster %q: %s.", found.id, d.Errors()[0].Summary()))
		return tftypes.Value{}, false
	}
	if readSSH {
		// A failed read leaves the planned value, as the readback does when its read fails.
		users, reported, _ := r.readSSHAccess(ctx, found.target, found.id, planned.SSHAccess)
		if reported && (!noSSHUsers(users) || noSSHUsers(got.SSHAccess)) {
			got.SSHAccess = users
		}
	}
	got.SSHAccess = sshAccessWithoutUnknownCredentials(ctx, got.SSHAccess, &d)
	recorded := tfsdk.State{Schema: plan.Schema, Raw: tftypes.NewValue(plan.Raw.Type(), nil)}
	if d := recorded.Set(ctx, &got); d.HasError() {
		diags.Append(d...)
		return tftypes.Value{}, false
	}
	return recorded.Raw, true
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

func adoptInputs() []string {
	return []string{
		nameClusterType, nameDescription, nameDisplayName, nameNodePool, nameSecurityGroups,
		nameSSHAccess, nameStorageCeilingGiB, "tags",
	}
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
	for _, name := range adoptInputs() {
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
