package provider

import (
	"context"
	"fmt"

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

const untaintCommand = "    terraform untaint <address>\n"

func hardwareIDAttribute(name string) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true,
		MarkdownDescription: name +
			" name, the one the platform shows, and the id this resource is imported by. Lower-case " +
			"letters, digits and hyphens, starting with a letter. The plan can use this ID to look up the " +
			"resource before create. If a create stopped waiting, the platform may still be building it. " +
			"A replacement plan warns and gives the steps to keep waiting.",
		PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
		Validators:    idValidators(),
	}
}

func generatedIDAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:            true,
		Computed:            true,
		MarkdownDescription: description,
		PlanModifiers: []planmodifier.String{
			stringplanmodifier.RequiresReplace(),
			stringplanmodifier.UseStateForUnknown(),
		},
		Validators: idValidators(),
	}
}

func knownPlanString(ctx context.Context, plan tfsdk.Plan, name string) (string, bool) {
	var value types.String
	if plan.GetAttribute(ctx, path.Root(name), &value).HasError() || value.IsUnknown() {
		return "", false
	}
	return value.ValueString(), value.ValueString() != ""
}

func plannedTarget(ctx context.Context, meta *Meta, plan tfsdk.Plan) (clusterTarget, string, bool) {
	id, known := knownPlanString(ctx, plan, "id")
	var region, project types.String
	if !known ||
		plan.GetAttribute(ctx, path.Root(nameRegion), &region).HasError() ||
		plan.GetAttribute(ctx, path.Root(nameProject), &project).HasError() {
		return clusterTarget{}, "", false
	}
	target, ok := knownTarget(meta, region, project)
	return target, id, ok
}

type existing struct {
	kind, resourceName string
	target             clusterTarget
	id, state          string
	tagged             bool
	busyNote           string
	keeps              bool
}

func (e existing) warnImport(diags *diag.Diagnostics, importID string) {
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q already exists", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("A create from empty state fails when this id is in use. If another "+
			"configuration manages the %s, choose another `id`. To manage it here, import it, %s.\n\n"+
			"    terraform import <address> %s", e.kind, addressHint(e.resourceName), importID)))
}

// A warning, because a refusal would stop `terraform destroy`, which runs this plan first.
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

func (e existing) refuse(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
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
			untaintCommand+
			"    terraform apply\n\n"+
			"If this state should manage it and doesn't yet, import it with `terraform import <address> %s`. "+
			"Otherwise choose another `id`. To replace it on purpose, set `allow_replace = true` on this "+
			"resource. Nothing was sent: the plan was refused.\n\n"+
			"`terraform destroy` runs this plan first to refresh state, so it's refused too while this state "+
			"holds the %s tainted. To destroy it, untaint it first:\n\n"+
			untaintCommand+
			"    terraform destroy\n\n"+
			"If this state doesn't hold it, `terraform destroy -refresh=false` skips that plan and destroys the "+
			"rest of the configuration, leaving the %s alone.",
		e.kind, e.id, e.state, e.kind, addressHint(e.resourceName), scopedImportID(e.target)(e.id), e.kind, e.kind)))
}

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
		untaintCommand+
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

var inFlight = map[string]string{creatingState: "created", "updating": "updated"}

func readPlanned(ctx context.Context, meta *Meta, plan tfsdk.Plan, kind, suffix string,
	read func(target clusterTarget, id string) (state string, ok bool, err error)) (existing, bool) {
	target, id, ok := plannedTarget(ctx, meta, plan)
	if !ok {
		return existing{}, false
	}
	state, ok, err := read(target, id)
	if err != nil {
		tflog.Debug(ctx, "the plan-time read of the "+kind+" failed", map[string]any{nameError: redactDiagnosticText(err.Error())})
	}
	if !ok || state == stateDeleting || state == "deleted" {
		return existing{}, false
	}
	return existing{kind: kind, resourceName: ResourceName(suffix), target: target, id: id, state: state}, true
}

type ownedBy func(ctx context.Context, target clusterTarget, id string) (owner, importID string, ok bool)

type ownedKind struct{ kind, resourceName, attribute string }

func refuseOwnedCreate(ctx context.Context, meta *Meta, k ownedKind, read ownedBy,
	req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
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
		fmt.Sprintf("The %s %q is owned by the platform", k.kind, id),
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
			aKindMidSentence(k.kind), id, k.attribute, owner, k.kind, addressHint(k.resourceName), importID, k.kind)))
}
