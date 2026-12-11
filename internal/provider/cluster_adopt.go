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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// An exact, nonempty token proves provenance, and apply needs a UID before it
// can record the row.
func matchesCreateToken(configured, actual string) bool {
	return configured != "" && actual == configured
}

func refuseAdoptionWithoutUID(diags *diag.Diagnostics, uid string) bool {
	if uid != "" {
		return false
	}
	diags.AddError("Could not confirm the cluster's identity", "The token-matched cluster lookup returned no UID. Nothing was adopted. Plan again.")
	return true
}

func clusterCreateLookup(h heldCluster, observed *clusterCreateObservation) func(context.Context, string) createLookup {
	return func(ctx context.Context, id string) createLookup {
		lookup := h
		lookup.id = id
		a := lookup.get(ctx)
		switch a.kind {
		case clusterGone:
			return createLookup{}
		case clusterUnbound:
			observed.see(*a.cluster)
			return createLookup{found: true, token: createTokenOf(presentMap(a.cluster.Tags)), uid: a.uid}
		default:
			return createLookup{resp: a.response, body: a.raw, err: a.transport}
		}
	}
}

// adoptCluster is import's unattended counterpart: it checks without creating,
// and absence is a clean exit.
func (c convergingCreate) adoptCluster(ctx context.Context) (createOutcome, createdAs, diag.Diagnostics) {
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
	if refuseAdoptionWithoutUID(&diags, l.uid) {
		return createFailed, createdAs{}, diags
	}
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
	cluster k0rdent.Cluster
}

// state is the plan's prior state, which an import block's plan refreshes.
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
			kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), target: target, id: id,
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
		// A plan's refresh drops a row whose cluster is gone, so prior
		// state over a 404 is a saved plan applied after the cluster went.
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

// held is true when the plan has prior state, as an import block's plan does.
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

// Settings that control Terraform's next operation stay configurable, and
// everything else comes from the refresh or import.
func adoptInputs() []string {
	return []string{
		"cluster_type", "description", "display_name", "node_pool", "security_groups",
		"ssh_access", nameStorageCeilingGiB, "tags",
	}
}

func planAdoptedCluster(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() {
		return
	}
	var prior, configured, planned map[string]tftypes.Value
	if req.State.Raw.As(&prior) != nil || req.Config.Raw.As(&configured) != nil || resp.Plan.Raw.As(&planned) != nil {
		resp.Diagnostics.AddError("The adopt plan couldn't read cluster state", "Plan again to refresh the cluster before adopting it.")
		return
	}
	for _, name := range adoptInputs() {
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
	if value := configured["ssh_public_keys_wo"]; !value.IsNull() {
		resp.Diagnostics.AddAttributeWarning(path.Root("ssh_public_keys_wo"), "Adopt-only ignores configured SSH keys",
			"This run doesn't change or compare `ssh_public_keys_wo`. Set `adopt_only = false` to apply a change to the cluster.")
	}
	resp.RequiresReplace = slices.DeleteFunc(resp.RequiresReplace, func(p path.Path) bool {
		for _, name := range adoptInputs() {
			if p.Equal(path.Root(name)) {
				return true
			}
		}
		return false
	})
	for name, attribute := range resp.Plan.Schema.GetAttributes() {
		if attribute.IsComputed() && !attribute.IsOptional() {
			planned[name] = prior[name]
		}
	}
	resp.Plan.Raw = tftypes.NewValue(resp.Plan.Raw.Type(), planned)
}

var clusterResumeMetadata = []string{"display_name", "description", "tags"}

// An omitted optional value still clears that metadata, as it did before
// adopt-only.
func planUnconfiguredClusterMetadata(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Plan.Raw.IsNull() || req.Config.Raw.IsNull() {
		return
	}
	for name, zero := range map[string]any{
		"display_name": types.StringNull(),
		"description":  types.StringNull(),
		"tags":         types.MapNull(types.StringType),
	} {
		p := path.Root(name)
		var value attr.Value
		resp.Diagnostics.Append(req.Config.GetAttribute(ctx, p, &value)...)
		if value != nil && value.IsNull() {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, p, zero)...)
		}
	}
}
