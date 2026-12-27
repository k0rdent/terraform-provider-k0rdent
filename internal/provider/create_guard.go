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

// hardwareIDAttribute is a cluster's or an instance group's `id`. Required,
// unlike the generated id other kinds offer, so that a plan to create one can
// read it first: Terraform plans the replacement of a tainted object with no
// prior state, where an id made inside Create would be unknown. The platform
// cannot rename one, so a change replaces it.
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

// plannedTarget is the id and scope a plan to create names, or false when one of
// them isn't known yet and there is nothing to read.
func plannedTarget(ctx context.Context, meta *Meta, plan tfsdk.Plan) (clusterTarget, string, bool) {
	var id, region, project types.String
	if plan.GetAttribute(ctx, path.Root("id"), &id).HasError() ||
		plan.GetAttribute(ctx, path.Root("region"), &region).HasError() ||
		plan.GetAttribute(ctx, path.Root("project"), &project).HasError() {
		return clusterTarget{}, "", false
	}
	if id.IsNull() || id.IsUnknown() || id.ValueString() == "" {
		return clusterTarget{}, "", false
	}
	target, ok := knownTarget(meta, region, project)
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

// warnDropped warns instead of refusing for an object this command's refresh
// just removed from state, because a refusal would stop `terraform destroy`,
// which runs this plan first. An apply plans again in a new process, where the
// guard refuses, so nothing is sent.
func (e existing) warnDropped(diags *diag.Diagnostics, importAdvice bool) {
	next := "Choose another `id`, or remove the resource from the configuration."
	if importAdvice {
		next = fmt.Sprintf("To manage the %s that's there, import it with `terraform import <address> %s`, "+
			"%s. Otherwise choose another "+
			"`id`, or remove the resource from the configuration.", e.kind, scopedImportID(e.target)(e.id), addressHint(e.resourceName))
	}
	diags.AddAttributeWarning(path.Root("id"),
		fmt.Sprintf("Another %s has the name %q", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The refresh removed this state's %s %q, because the platform's %s "+
			"with that name is another one, now `%s`. The configuration still has the name, so this plan "+
			"creates it. `terraform destroy` finishes. `terraform apply` is refused when it plans again, and "+
			"sends nothing. %s", e.kind, e.id, e.kind, e.state, next)))
}

// refuse fails the plan for an object the platform already holds under the
// configured id that carries no create token from this provider, and says how to
// keep it, replace it, or leave it alone. No token doesn't mean no Terraform
// apply made it: an import has none, and neither has one whose tags an older
// provider updated.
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
			"If this state holds it, as an import or a failed apply leaves it, keep it, %s:\n\n"+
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
		e.kind, e.id, e.state, e.kind, addressHint(e.resourceName), scopedImportID(e.target)(e.id), e.kind, e.kind)))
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

// warnReplacing passes a plan to create over an object the provider can take for
// this configuration's, and says what applying it does. A tainted object plans
// this way, and so does the plan a destroy refreshes with, which the provider
// can't tell apart, so refusing would block the destroy. Nor can it tell whether
// this state holds the object at all: a second configuration naming the same id
// plans the same create.
func (e existing) warnReplacing(diags *diag.Diagnostics) {
	notHeld := fmt.Sprintf("If this state doesn't hold it, applying replaces nothing: the create fails with "+
		"\"already exists\" and nothing is deleted. If another configuration or workspace manages it, choose "+
		"another `id` for this one. If none does, import it, %s:\n\n"+
		"    terraform import <address> %s",
		addressHint(e.resourceName), scopedImportID(e.target)(e.id))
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
	keep := fmt.Sprintf("To keep it and wait for it instead, %s:\n\n"+
		"    terraform untaint <address>\n"+
		"    terraform apply\n\n", addressHint(e.resourceName))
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

func aKindMidSentence(kind string) string {
	s := aKind(kind)
	return strings.ToLower(s[:1]) + s[1:]
}

// aKind is kind with its indefinite article, capitalized: "A cluster".
func aKind(kind string) string {
	if kind != "" && strings.ContainsRune("aeiou", rune(kind[0])) {
		return "An " + kind
	}
	return "A " + kind
}

// inFlight are the states an object is still being built or changed in, by
// the word a sentence uses for each.
var inFlight = map[string]string{creatingState: "created", "updating": "updated"}

// refuseExisting is createGuard for a cluster. One carrying this provider's
// create token warns for replacement handling, since a Terraform apply made it
// and a tainted plan to replace it is also the plan a destroy refreshes with. An
// untagged row matching a dropped object warns too. Any other untagged row gets
// the durable-token mismatch refusal when configuration supplies a token, or the
// ownership refusal otherwise.
func (r *clusterResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, diags *diag.Diagnostics) {
	configuredToken := configuredCreateToken(ctx, config, diags)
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
	var a clusterAnswer
	found, ok := readPlanned(ctx, r.meta, plan, "cluster", clusterResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		a = readPlannedCluster(ctx, heldCluster{client: r.meta.Client, target: target, id: id})
		if !a.accepted() {
			return "", false, a.transport
		}
		return stateString(a.cluster.State), true, nil
	})
	if !ok {
		return
	}
	found.tagged, found.keeps = true, onCreate.ValueString() == createTimeoutKeeps
	found.busyNote = " With `on_destroy_busy = \"wait\"`, it waits for the operation to finish instead of " +
		"cancelling it."
	r.reportExistingCreate(ctx, plan, diags, found, a, configuredToken, adoptOnly)
}

func (r *clusterResource) reportExistingCreate(ctx context.Context, plan tfsdk.Plan, diags *diag.Diagnostics,
	found existing, a clusterAnswer, configuredToken types.String, adoptOnly types.Bool) {
	id, token := found.id, createTokenOf(presentMap(a.cluster.Tags))
	if configuredToken.IsUnknown() {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The create token for cluster %q isn't known at plan time", id),
			"If this plan lists a create for it, applying requires the original token before it can adopt. If it lists a replace, applying deletes the cluster first.")
		return
	}
	if matchesCreateToken(configuredToken.ValueString(), token) {
		found.warnTokenMatch(diags, adoptOnly.ValueBool())
		if !adoptOnly.ValueBool() {
			r.warnPlainCreateDrift(ctx, adoptedCreate{target: found.target, id: id, cluster: *a.cluster}, plan, diags)
		}
		return
	}
	if adoptOnly.ValueBool() {
		found.refuseAdopt(diags, token, false)
		return
	}
	if token == "" && a.uid != "" && wasDropped(id, a.uid) {
		found.warnDropped(diags, configuredToken.IsNull())
		return
	}
	if !configuredToken.IsNull() {
		found.reportConfiguredTokenMismatch(diags, token)
		return
	}
	if token != "" {
		found.warnReplacing(diags)
		return
	}
	found.refuse(diags)
}

func (e existing) reportConfiguredTokenMismatch(diags *diag.Diagnostics, token string) {
	if token == "" {
		e.refuseTokenMismatch(diags)
	} else {
		diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Cluster %q has a different create token", e.id),
			"If this plan lists a create for it, applying refuses to adopt it. If it lists a replace, applying deletes the cluster first. Only apply a replacement if that's what you intend.")
	}
}

// refuseExisting is createGuard for an instance group. It has no tags to carry a
// create token, so it passes on its state alone, since refusing one would block
// the destroy of a tainted group. A group this state doesn't hold fails at apply
// instead, by the create's 409, and nothing is deleted first.
func (r *instanceGroupResource) refuseExisting(ctx context.Context, plan tfsdk.Plan, _ tfsdk.Config, diags *diag.Diagnostics) {
	found, ok := readPlanned(ctx, r.meta, plan, "instance group", instanceGroupResourceSuffix, func(target clusterTarget, id string) (string, bool, error) {
		got, err := r.meta.Client.GetInstanceGroupWithResponse(ctx, target.region, target.project, id, nil)
		if err != nil || got.JSON200 == nil {
			return "", false, err
		}
		return stateString(got.JSON200.State), true, nil
	})
	if ok {
		found.warnReplacing(diags)
	}
}

// readPlanned is a create guard's plan-time read under the configured id: what
// read found there, as an existing of kind with the state read gave. It's false
// when there's nothing to read yet, when read found nothing or failed, which
// leaves it to the create, or when the object is going away. A failed read is
// only logged.
func readPlanned(ctx context.Context, meta *Meta, plan tfsdk.Plan, kind, suffix string,
	read func(target clusterTarget, id string) (state string, ok bool, err error)) (existing, bool) {
	target, id, ok := plannedTarget(ctx, meta, plan)
	if !ok || meta == nil || meta.Client == nil {
		return existing{}, false
	}
	state, ok, err := read(target, id)
	if err != nil {
		tflog.Debug(ctx, "the plan-time read of the "+kind+" failed", map[string]any{"error": redactDiagnosticText(err.Error())})
	}
	if !ok || state == "deleting" || state == "deleted" {
		return existing{}, false
	}
	return existing{kind: kind, resourceName: ResourceName(suffix), target: target, id: id, state: state}, true
}

// ownedBy is what a plan-time read found the platform holds under an id: the
// value of the attribute that says the platform owns it, and the id to import it
// by. ok is false for an object the tenant owns, none, or a read that failed,
// which leaves it to the create as before.
type ownedBy func(ctx context.Context, target clusterTarget, id string) (owner, importID string, ok bool)

// refuseOwnedCreate fails a plan to create an object the platform holds under the
// configured id and owns. `terraform apply -replace` plans one for an object this
// state holds, and applying it would drop the object from state
// (forgetPlatformOwned), then fail the create on the taken id. A configuration
// naming one this state doesn't hold fails the same create.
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
			"doesn't, import it, %s:\n\n"+
			"    terraform import <address> %s\n\n"+
			"Otherwise choose another `id`. `terraform destroy` runs this plan first, so it's refused too while "+
			"this state doesn't hold the %s. `terraform destroy -refresh=false` skips that plan and destroys the "+
			"rest of the configuration.",
			aKindMidSentence(kind), id, attribute, owner, kind, addressHint(resourceName), importID, kind)))
}
