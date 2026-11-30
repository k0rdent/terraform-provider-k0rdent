package provider

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// The plan-time read behind createGuard. See replace_guard_resource.go.

// hardwareIDAttribute is a cluster's or an instance group's `id`. It's
// required, unlike the generated id other kinds offer, so that a plan to
// create one can read it first: Terraform plans the replacement of a tainted
// object with no prior state, and an id made inside Create would be unknown
// there. The platform can't rename one, so a change replaces it.
func hardwareIDAttribute(name string) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true,
		MarkdownDescription: name + " name, the one the platform shows, and the id this resource is imported " +
			"by. Lower-case letters, digits and hyphens, starting with a letter. Required, so that a plan " +
			"can read it before creating it: a create that stopped waiting leaves it still being built, and " +
			"the plan that would replace it warns so, with the way to wait for it instead.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		Validators:    idValidators(),
	}
}

// plannedTarget is the id and scope a plan to create names, or false when
// one of them isn't known yet and there is nothing to read.
func plannedTarget(ctx context.Context, meta *Meta, plan tfsdk.Plan) (clusterTarget, string, bool) {
	var id, region, project types.String
	if plan.GetAttribute(ctx, path.Root("id"), &id).HasError() ||
		plan.GetAttribute(ctx, path.Root("region"), &region).HasError() ||
		plan.GetAttribute(ctx, path.Root("project"), &project).HasError() {
		return clusterTarget{}, "", false
	}
	if id.IsNull() || id.IsUnknown() || id.ValueString() == "" || region.IsUnknown() || project.IsUnknown() {
		return clusterTarget{}, "", false
	}
	var ignored diag.Diagnostics
	target, ok := resolveScope(meta, region, project, &ignored)
	return target, id.ValueString(), ok
}

// existing is what the plan-time read found under the configured id.
type existing struct {
	kind, resourceName string
	target             clusterTarget
	id, state          string
	// tagged is false for a kind with no tags to carry a create token.
	tagged bool
	// busyNote follows what applying does to one still being built, when
	// the kind can be told to wait for it instead.
	busyNote string
	// keeps is a configuration that `on_create_timeout = "keep"` recovers
	// with a plan and an apply, so no `untaint` is advised.
	keeps bool
}

// warnDropped warns instead of refusing for an object this command's
// refresh just removed from state, because it holds the id. Refused, the
// plan would stop `terraform destroy`, which runs it first. An apply plans
// again in a new process, where the guard refuses, so nothing is sent.
func (e existing) warnDropped(diags *diag.Diagnostics, importAdvice bool) {
	next := "Choose another `id`, or remove the resource from the configuration."
	if importAdvice {
		next = fmt.Sprintf("To manage the %s that's there, import it with `terraform import <address> %s`, "+
			"replacing <address> with this resource's address, such as %s.example. Otherwise choose another "+
			"`id`, or remove the resource from the configuration.", e.kind, scopedImportID(e.target)(e.id), e.resourceName)
	}
	diags.AddAttributeWarning(path.Root("id"),
		fmt.Sprintf("Another %s has the name %q", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The refresh removed this state's %s %q, because the platform's %s "+
			"with that name is another one, now `%s`. The configuration still has the name, so this plan "+
			"creates it. `terraform destroy` finishes. `terraform apply` is refused when it plans again, and "+
			"sends nothing. %s", e.kind, e.id, e.kind, e.state, next)))
}

// refuse fails the plan for an object the platform already holds under the
// configured id that carries no create token from this provider, and says how
// to keep it, replace it, or leave it alone. No token doesn't mean no
// Terraform apply made it: an imported cluster has none, and neither has one
// whose tags an older provider updated, so the advice covers this state
// holding it too.
func (e existing) refuse(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
	// Under keep no create leaves the row tainted, so there's nothing to untaint.
	if e.keeps {
		diags.AddAttributeError(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
			"The platform reports %s %q as `%s`, and it carries no create token from this provider, so this "+
				"configuration can't adopt it, and this plan would create a second %s under an id that's taken. "+
				"Choose another `id`, or set `allow_replace = true` on this resource to replace it on purpose. "+
				"Nothing was sent: the plan was refused.\n\n"+
				"`terraform destroy` runs this plan first to refresh state, so it's refused too. "+
				"`terraform destroy -refresh=false` skips that plan and destroys the rest of the configuration, "+
				"leaving the %s alone.", e.kind, e.id, e.state, e.kind, e.kind)))
		return
	}
	diags.AddAttributeError(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`, and it carries no create token from this provider. This plan "+
			"would create it, so the provider can't tell this state's tainted copy of it from a second %s "+
			"under an id that's taken.\n\n"+
			"If this state holds it, as an import or a failed apply leaves it, keep it, replacing <address> "+
			"with this resource's address, such as %s.example:\n\n"+
			"    terraform untaint <address>\n"+
			"    terraform apply\n\n"+
			"If this state should manage it and doesn't yet, import it with `terraform import <address> %s`. "+
			"Otherwise choose another `id`. To replace it on purpose, set `allow_replace = true` on this "+
			"resource. Nothing was sent: the plan was refused.\n\n"+
			"`terraform destroy` runs this plan first to refresh state, so it's refused too while this state "+
			"holds the %s tainted. To destroy it, untaint it first:\n\n"+
			"    terraform untaint <address>\n"+
			"    terraform destroy\n\n"+
			"If this state doesn't hold it, `terraform destroy -refresh=false` skips that plan and destroys the "+
			"rest of the configuration, leaving the %s alone.",
		e.kind, e.id, e.state, e.kind, e.resourceName, scopedImportID(e.target)(e.id), e.kind, e.kind)))
}

// refuseTokenMismatch refuses an untagged cluster when configuration supplied
// a durable token, and names the values an interrupted run has to reuse.
func (e existing) refuseTokenMismatch(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists with different provenance", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s with different provenance", e.kind, e.id, verb)
	}
	diags.AddAttributeError(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`, and it carries no create token. This configuration supplied "+
			"`create_token`, which must match exactly, so the provider won't adopt it. Nothing was recorded "+
			"or deleted. If an interrupted run of this configuration created it, pass the same `create_token` "+
			"that run used, with the same `id`, `region`, and `project`. Otherwise choose another `id`.",
		e.kind, e.id, e.state)))
}

// Terraform plans a tainted replacement with null prior state and no prior
// private data, just like a new create. Only the listed action distinguishes them.
func (e existing) warnTokenMatch(diags *diag.Diagnostics, adoptOnly bool) {
	adopt := "If this plan lists a create for it, applying sends a create request. If the platform answers 409 and the token still matches, " +
		"the provider adopts the cluster, records its UID and waits for it. An already failed cluster requires `on_create_timeout = \"keep\"`."
	replace := "If it lists a replace, applying starts with a delete of the cluster held in state. If the delete succeeds, it sends a create request."
	if _, busy := inFlight[e.state]; busy {
		replace += " A busy delete cancels the running operation by default." + e.busyNote
	}
	if adoptOnly {
		adopt = "If this plan lists a create for it, applying adopts it, records its UID and state without waiting, and sends no create request."
		replace = "If it lists a replace, don't apply it. Terraform would delete the cluster before the provider can adopt it."
	}
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q matches the configured create token", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q as `%s`. Its create token equals the `create_token` this configuration supplied. %s %s",
			e.kind, e.id, e.state, adopt, replace)))
}

// refuseAdopt rejects absent or different provenance during adopt-only,
// before anything can be created. held is true when the plan has prior
// state, as an import block's plan does.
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

// warnReplacing passes a plan to create over an object the provider can
// take for this configuration's, and says what applying it does. A tainted
// object plans this way, and so does the plan a destroy refreshes with, which
// the provider can't tell apart: refusing it would block the destroy. So the
// plan passes in every state. Nor can the provider tell whether this state
// holds the object at all: a second configuration that names the same id
// plans the same create. So the warning says what each case does, and how to
// keep the object instead. It's in front of the approval, as the cancel it
// names would be.
func (e existing) warnReplacing(diags *diag.Diagnostics) {
	notHeld := fmt.Sprintf("If this state doesn't hold it, applying replaces nothing: the create fails with "+
		"\"already exists\" and nothing is deleted. If another configuration or workspace manages it, choose "+
		"another `id` for this one. If none does, import it, replacing <address> with this resource's "+
		"address, such as %s.example:\n\n"+
		"    terraform import <address> %s",
		e.resourceName, scopedImportID(e.target)(e.id))
	origin := aKind(e.kind) + " has no tags to carry a create token, so it passes on its state alone."
	if e.tagged {
		origin = "It carries this provider's create token, so a Terraform apply made it."
	}
	if e.state == "failed" {
		diags.AddAttributeWarning(path.Root("id"),
			fmt.Sprintf("The %s %q failed: applying this plan replaces it if this state holds it", e.kind, e.id),
			redactDiagnosticText(fmt.Sprintf("The platform reports %s %q as `failed`. %s If this state holds it, "+
				"a failed create leaves it tainted, so applying this plan deletes it and creates it again. Its "+
				"delete can fail the way its create did. To only remove it, run `terraform destroy` instead.\n\n%s",
				e.kind, e.id, origin, notHeld)))
		return
	}
	keep := fmt.Sprintf("To keep it and wait for it instead, replacing <address> with this resource's address, "+
		"such as %s.example:\n\n"+
		"    terraform untaint <address>\n"+
		"    terraform apply\n\n", e.resourceName)
	if e.keeps {
		keep = ""
	}
	summary := fmt.Sprintf("The %s %q exists: applying this plan replaces it if this state holds it", e.kind, e.id)
	does := "applying this plan deletes it and creates it again. An earlier apply may have stopped waiting " +
		"for it before it finished."
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s: applying this plan cancels it if this state holds it",
			e.kind, e.id, verb)
		does = fmt.Sprintf("applying this plan stops what the platform is still doing, deletes the %s, and "+
			"creates it again.%s", e.kind, e.busyNote)
	}
	diags.AddAttributeWarning(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`. %s If this state holds it tainted, as a create that stopped "+
			"waiting leaves it, %s\n\n%s%s", e.kind, e.id, e.state, origin, does, keep, notHeld)))
}

// aKindMidSentence is aKind for the middle of a sentence: "an instance group".
func aKindMidSentence(kind string) string {
	s := aKind(kind)
	return strings.ToLower(s[:1]) + s[1:]
}

// aKind is kind with its indefinite article, capitalized to start a sentence:
// "A cluster", "An instance group".
func aKind(kind string) string {
	if kind != "" && strings.ContainsRune("aeiou", rune(kind[0])) {
		return "An " + kind
	}
	return "A " + kind
}

// inFlight are the states an object is still being built or changed in, by
// the word a sentence uses for each.
var inFlight = map[string]string{creatingState: "created", "updating": "updated"}

// checkAdoptOnly refuses absent configuration or wrong provenance on any
// adopt plan, including the resource state refreshed by an import block.
// state is the plan's prior state.
func (r *clusterResource) checkAdoptOnly(ctx context.Context, plan tfsdk.Plan, state tfsdk.State, config tfsdk.Config, diags *diag.Diagnostics) {
	var adoptOnly types.Bool
	diags.Append(plan.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &adoptOnly)...)
	if diags.HasError() || !adoptOnly.ValueBool() {
		return
	}
	configuredToken := types.StringNull()
	diags.Append(config.GetAttribute(ctx, path.Root(createTokenAttribute), &configuredToken)...)
	if diags.HasError() {
		return
	}
	if configuredToken.IsNull() {
		diags.AddAttributeError(path.Root(adoptOnlyAttribute), "Adopt-only requires a create token",
			"Set a non-empty `create_token` to prove which interrupted create this configuration owns, or remove `adopt_only`. No lookup or create was sent.")
		return
	}
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok || r.meta == nil || r.meta.Client == nil {
		return
	}
	got, err := r.meta.Client.GetClusterWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil {
		addAPIError(diags, "read the cluster before adopting it", nil, nil, err)
		return
	}
	held := !state.Raw.IsNull()
	if got.JSON200 == nil {
		if held && isNotFound(got.HTTPResponse, got.Body) {
			// A plan's refresh drops a row whose cluster is gone, so prior
			// state over a 404 is a saved plan applied after the cluster went.
			diags.AddAttributeError(path.Root("id"), fmt.Sprintf("The cluster %q is gone", id),
				fmt.Sprintf("This plan adopts cluster %q, which state holds, but the platform now answers 404 for "+
					"it. Nothing was recorded, created or deleted. Run `terraform plan` again: its refresh drops "+
					"the row, and the lookup plans no managed cluster.", id))
		}
		return
	}
	token := createTokenOf(presentMap(got.JSON200.Tags))
	if configuredToken.IsUnknown() || token == configuredToken.ValueString() {
		return
	}
	found := existing{
		kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), target: target, id: id,
		state: stateString(got.JSON200.State), tagged: true,
	}
	found.refuseAdopt(diags, token, held)
}

// refuseExisting is createGuard for a cluster. One that carries this
// provider's create token warns for replacement handling: a Terraform apply
// made it, and when it's tainted, the plan to replace it is also the plan a
// destroy refreshes with. An untagged row matching a dropped object warns too.
// Any other untagged row gets the durable-token mismatch refusal when
// configuration supplies a token, or the ordinary ownership refusal otherwise.
func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok || r.meta == nil || r.meta.Client == nil {
		return
	}
	configuredToken := types.StringNull()
	if !config.Raw.IsNull() {
		diags.Append(config.GetAttribute(ctx, path.Root(createTokenAttribute), &configuredToken)...)
	}
	if diags.HasError() {
		return
	}
	var adoptOnly types.Bool
	var onCreate types.String
	diags.Append(plan.GetAttribute(ctx, path.Root(adoptOnlyAttribute), &adoptOnly)...)
	diags.Append(plan.GetAttribute(ctx, path.Root(onCreateTimeoutAttribute), &onCreate)...)
	if diags.HasError() {
		return
	}
	got, err := r.meta.Client.GetClusterWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil || got.JSON200 == nil {
		// A 404 is a create like any other. A read that failed leaves it to
		// the create, which reads the id back on a 409.
		if err != nil {
			tflog.Debug(ctx, "the plan-time read of the cluster failed", map[string]any{"error": redactDiagnosticText(err.Error())})
		}
		return
	}
	state := stateString(got.JSON200.State)
	token := createTokenOf(presentMap(got.JSON200.Tags))
	if state == "deleting" || state == "deleted" {
		return
	}
	found := existing{
		kind: "cluster", resourceName: ResourceName(clusterResourceSuffix), target: target, id: id, state: state,
		tagged: true, keeps: onCreate.ValueString() == createTimeoutKeeps,
		busyNote: " With `on_destroy_busy = \"wait\"`, it waits for the operation to finish instead of " +
			"cancelling it.",
	}
	if configuredToken.IsUnknown() {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The create token for cluster %q isn't known at plan time", id),
			"If this plan lists a create for it, applying requires the original token before it can adopt. If it lists a replace, applying deletes the cluster first.")
		return
	}
	if token != "" && token == configuredToken.ValueString() {
		found.warnTokenMatch(diags, adoptOnly.ValueBool())
		return
	}
	if adoptOnly.ValueBool() {
		found.refuseAdopt(diags, token, false)
		return
	}
	if token == "" && got.JSON200.Uid != nil && wasDropped(id, got.JSON200.Uid.String()) {
		found.warnDropped(diags, configuredToken.IsNull())
		return
	}
	if !configuredToken.IsNull() {
		if token == "" {
			found.refuseTokenMismatch(diags)
		} else {
			diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Cluster %q has a different create token", id),
				"If this plan lists a create for it, applying refuses to adopt it. If it lists a replace, applying deletes the cluster first. Only apply a replacement if that's what you intend.")
		}
		return
	}
	if token != "" {
		found.warnReplacing(diags)
		return
	}
	found.refuse(diags)
}

// refuseExisting is createGuard for an instance group. An instance group has
// no tags to carry a create token, so it passes on its state alone, with a
// warning: refusing one would block the destroy of a tainted group. A group
// this state doesn't hold fails at apply instead, by the create's 409, and
// nothing is deleted first.
func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	target, id, ok := plannedTarget(ctx, r.meta, plan)
	if !ok || r.meta == nil || r.meta.Client == nil {
		return
	}
	got, err := r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, id, nil)
	if err != nil || got.JSON200 == nil {
		if err != nil {
			tflog.Debug(ctx, "the plan-time read of the instance group failed", map[string]any{"error": redactDiagnosticText(err.Error())})
		}
		return
	}
	state := stateString(got.JSON200.State)
	if state == "deleting" || state == "deleted" {
		return
	}
	existing{
		kind: "instance group", resourceName: ResourceName(instanceGroupResourceSuffix), target: target, id: id,
		state: state,
	}.warnReplacing(diags)
}

// ownedBy is what a plan-time read found the platform holds under an id:
// the value of the attribute that says the platform owns it, and the id to
// import it by. ok is false for an object the tenant owns, none, or a read
// that failed, which leaves it to the create as before.
type ownedBy func(ctx context.Context, target clusterTarget, id string) (owner, importID string, ok bool)

// refuseOwnedCreate fails a plan to create an object the platform holds under
// the configured id and owns. `terraform apply -replace` plans one for an
// object this state holds, and applying it would drop the object from state
// (forgetPlatformOwned), then fail the create on the taken id. A
// configuration that names one this state doesn't hold fails the same create.
func refuseOwnedCreate(ctx context.Context, meta *Meta, kind, resourceName, attribute string, read ownedBy,
	req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() || meta == nil || meta.Client == nil {
		return
	}
	target, id, ok := plannedTarget(ctx, meta, resp.Plan)
	if !ok {
		return
	}
	owner, importID, owned := read(ctx, target, id)
	if !owned {
		return
	}
	resp.Diagnostics.AddAttributeError(path.Root("id"),
		fmt.Sprintf("The %s %q is owned by the platform", kind, id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q with `%s` %q, so the platform provisioned "+
			"it, and the tenant API rejects any write to it or delete of it. This plan would create it, which "+
			"fails on the taken id, and under `terraform apply -replace` it would first remove the %s from "+
			"state. So the plan is refused and nothing was sent.\n\n"+
			"If this state holds it, as it does for `terraform apply -replace`, apply without `-replace`. If it "+
			"doesn't, import it, replacing <address> with this resource's address, such as %s.example:\n\n"+
			"    terraform import <address> %s\n\n"+
			"Otherwise choose another `id`. `terraform destroy` runs this plan first, so it's refused too while "+
			"this state doesn't hold the %s. `terraform destroy -refresh=false` skips that plan and destroys the "+
			"rest of the configuration.",
			aKindMidSentence(kind), id, attribute, owner, kind, resourceName, importID, kind)))
}
