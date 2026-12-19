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

const untaintCommand = "    terraform untaint <address>\n"

func hardwareIDAttribute(name string) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true,
		MarkdownDescription: name +
			" name, the one the platform shows, and the id this resource is imported by. Lower-case " +
			"letters, digits and hyphens, starting with a letter. The plan can use this ID to look up the " +
			"resource before create. If a create stopped waiting, the platform may still be building it. " +
			"A replacement plan warns when that create can resume, and gives the untaint or busy-policy steps.",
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
			warnRandomCreateID{},
		},
		Validators: idValidators(),
	}
}

type warnRandomCreateID struct{ described }

func (warnRandomCreateID) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	if !req.State.Raw.IsNull() || req.Plan.Raw.IsNull() || !req.ConfigValue.IsNull() {
		return
	}
	if token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics); token.IsNull() && !resp.Diagnostics.HasError() {
		resp.Diagnostics.AddAttributeWarning(req.Path, "A retry after an interrupted create can create a second object",
			"If apply stops before saving state, the next apply can duplicate this object, though a same-direction peering can conflict instead. Set `id` or `create_token` to make a retry safe.")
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
	return plannedTargetWithUnknownID(ctx, meta, plan, false)
}

func plannedTargetWithUnknownID(ctx context.Context, meta *Meta, plan tfsdk.Plan, allowUnknown bool) (clusterTarget, string, bool) {
	id, known := knownPlanString(ctx, plan, "id")
	var region, project types.String
	if (!known && !allowUnknown) ||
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

	keeps bool
}

const importRecoveryTaintCaveat = "Terraform hides taint from this lookup, so the provider can't tell an object " +
	"this state holds tainted from a create from empty state. If this state holds it tainted, Terraform plans " +
	"to replace it. If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n"

func (e existing) warnImportRecovery(diags *diag.Diagnostics, importID string, durableToken bool) {
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q already exists", e.kind, e.id),
		redactDiagnosticText(importRecoveryTaintCaveat+
			createRecoveryAdvice(e.kind, e.resourceName, importID, durableToken)))
}

// A warning, because a refusal would stop `terraform destroy`, which runs this plan first.
func (e existing) warnReusedID(diags *diag.Diagnostics, importAdvice bool) {
	next := "Choose another `id`, or remove the resource from the configuration."
	if importAdvice {
		next = fmt.Sprintf("After removing the old row, you can import the %s with `terraform import <address> %s`, "+
			"%s. Otherwise choose another "+
			"`id`, or remove the resource from the configuration.", e.kind, scopedImportID(e.target)(e.id), addressHint(e.resourceName))
	}
	diags.AddAttributeWarning(path.Root("id"),
		fmt.Sprintf("Another %s has the name %q", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The platform's %s %q is another one, now `%s`. "+
			"`terraform destroy` finishes by removing the old row. With this name still taken, "+
			"`terraform apply` is refused when it plans again, and sends nothing. %s", e.kind, e.id, e.state, next)))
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
				"Choose another `id`. If this state already holds it, set `allow_replace = true` on this resource to replace it on purpose. "+
				"Nothing was sent: the plan was refused.\n\n"+
				"`terraform destroy` runs this plan first to refresh state, so it's refused too. "+
				"Skipping refresh can still destroy a held %s. Verify its UID and check the replacement order before applying.", e.kind, e.id, e.state, e.kind, e.kind)))
		return
	}
	diags.AddAttributeError(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`, and it carries no create token from this provider. This plan "+
			"would create it, so the provider can't tell this state's tainted copy of it from a second %s "+
			"under an id that's taken.\n\n"+
			"If this state holds a tainted row, verify its UID before using these commands to keep it, %s:\n\n"+
			untaintCommand+
			"    terraform apply\n\n"+
			"If this state should manage it and doesn't yet, import it with `terraform import <address> %s`. "+
			"Otherwise choose another `id`. If this state already holds it and should be replaced, set `allow_replace = true` on this "+
			"resource. Nothing was sent: the plan was refused.\n\n"+
			"`terraform destroy` runs this plan first to refresh state, so it's refused too while this state "+
			"holds the %s tainted. To destroy it, verify its UID and confirm this state owns it before untainting it.\n\n"+
			untaintCommand+
			"    terraform destroy\n\n"+
			"Skipping refresh can still destroy a held %s.",
		e.kind, e.id, e.state, e.kind, addressHint(e.resourceName), scopedImportID(e.target)(e.id), e.kind, e.kind)))
}

func (e existing) replacementAdvice() string {
	return replacementRisk(e.kind) + " To keep a tainted row, verify its UID and run `terraform untaint <address>` before applying again."
}

func (e existing) warnUnownedReplacement(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
	diags.AddAttributeWarning(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`, and it carries no create token from this provider. %s If this state doesn't hold it, applying "+
			"refuses the create with \"already exists\" and deletes nothing.\n\n%s",
		e.kind, e.id, e.state, e.replacementAdvice(), createRecoveryAdvice(e.kind, e.resourceName, scopedImportID(e.target)(e.id), false))))
}

func (e existing) refuseTokenMismatch(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists with different provenance", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s with different provenance", e.kind, e.id, verb)
	}
	diags.AddAttributeError(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"The platform reports %s %q as `%s`, and it carries no create token. This configuration supplied "+
			"`create_token`, which must match exactly, so the provider won't adopt it. Nothing was recorded "+
			"or deleted.\n\n%s", e.kind, e.id, e.state,
		createRecoveryAdvice(e.kind, e.resourceName, scopedImportID(e.target)(e.id), true))))
}

func (e existing) warnTokenMismatch(diags *diag.Diagnostics) {
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Cluster %q has a different create token", e.id),
		"If this plan lists a create for it, applying refuses to adopt it."+tokenMismatchCauses+" If it lists a replace, check the order. "+e.replacementAdvice()+"\n\n"+
			redactDiagnosticText(createRecoveryAdvice(e.kind, e.resourceName, scopedImportID(e.target)(e.id), true)))
}

const conditionalUntaint = " If this state holds a tainted row you want to keep, verify its UID and untaint it before applying. Changing the timeout policy does not clear an earlier taint."

func (e existing) warnTokenMatch(diags *diag.Diagnostics, adoptOnly bool) {
	adopt := "If this plan lists a create for it and the token still matches, the provider adopts the cluster without sending a create request, " +
		"records its UID and waits for it. A settled claim transfers its receipt before success and applies planned changes in place. An unsettled claim fails retryably with no new state row. " +
		"Applying refuses a different ClusterType or changed `ssh_access` before any update. It refuses, with import advice when available, unexpected security groups, SSH users, or storage. " +
		"A platform without the SSH access listing needs import instead. The usual update refusals still apply. " +
		"An already failed cluster requires `on_create_timeout = \"keep\"`."
	replace := "If it lists a replace, check the order. " + replacementRisk(e.kind) + conditionalUntaint
	if adoptOnly {
		adopt = "If this plan lists a create for it, apply refuses direct adoption and sends no create request. Check for another owner and use explicit import."
		replace = "If it lists a replace, don't apply it. " + replacementRisk(e.kind) + conditionalUntaint
	}
	diags.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q matches the configured create token", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q as `%s`. Its create token equals the `create_token` this configuration supplied. %s %s",
			e.kind, e.id, e.state, adopt, replace)))
}

func refuseClaimInput(ds *diag.Diagnostics, kind, field, detail string) {
	ds.AddAttributeError(path.Root(field), "Cannot confirm a create-only setting on the claimed "+kind,
		detail+" The provider cannot change this setting in place. Restore the original settings and apply with the same create token. Nothing was changed or recorded in state.")
}

// claimedObject names an object found by its create token.
type claimedObject struct {
	kind, resourceName, id, importID string
}

// refuseUnasked refuses a token match carrying a setting this
// configuration's create wouldn't have made. A create token is a tag anyone
// who can tag objects in the project can copy, so it isn't proof on its own.
func (o claimedObject) refuseUnasked(ds *diag.Diagnostics, at path.Path, unequal string) {
	ds.AddAttributeError(at, o.refusalSummary(), o.refusalDetail(unequal,
		"every setting this configuration's create would have made reads back equal"))
}

func (o claimedObject) refusalSummary() string {
	return fmt.Sprintf("%s named %q already exists", aKind(o.kind), o.id)
}

func (o claimedObject) refusalDetail(unequal, required string) string {
	return redactDiagnosticText(fmt.Sprintf(
		"Reading %s %q back found one carrying the `create_token` this configuration supplied, but %s. It is not "+
			"taken over and nothing is recorded. A create token is a tag anyone who can tag objects in the project "+
			"can set, so a %s is taken over only when %s.\n\n%s", o.kind, o.id, unequal, o.kind, required,
		createRecoveryAdvice(o.kind, o.resourceName, o.importID, false)))
}

// warnPlatformChosen lists settings the configuration leaves to the platform
// where the API fixes no default, so a genuine retry can't be told from an
// object made elsewhere with the same token.
func (o claimedObject) warnPlatformChosen(ds *diag.Diagnostics, chosen []string) {
	if len(chosen) == 0 {
		return
	}
	ds.AddWarning(fmt.Sprintf("The claimed %s keeps settings the platform chose", o.kind), redactDiagnosticText(fmt.Sprintf(
		"The %s %q carries the `create_token` this configuration supplied, so it was taken over. The configuration "+
			"leaves these settings out and the API documents no default for them, so they can't show whether this "+
			"configuration's create made the %s:\n\n    %s\n\nIf one isn't what you expect, replace the %s with "+
			"`terraform apply -replace=<address>`. If the ID is derived, use a fresh `create_token` for replacement.", o.kind, o.id, o.kind, strings.Join(chosen, "\n    "), o.kind)))
}

func warnClaimRetry(ds *diag.Diagnostics) {
	ds.AddWarning("Retry with the original create token", "No state was recorded. Apply again with the same create token.")
}

func (e existing) warnReplacing(diags *diag.Diagnostics) {
	notHeld := "If this state doesn't hold it, applying replaces nothing: the create fails with " +
		"\"already exists\" and nothing is deleted. " +
		createRecoveryAdvice(e.kind, e.resourceName, scopedImportID(e.target)(e.id), false)
	origin := aKind(e.kind) + " has no tags to carry a create token, so it passes on its state alone."
	if e.tagged {
		origin = "It carries this provider's create token, which another apply can copy, so token and UID checks are still required."
	}
	summary := fmt.Sprintf("The %s %q already exists", e.kind, e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
	advice := replacementRisk(e.kind)
	if e.state == failedState {
		advice += " Its delete can fail the way its create did. To only remove it, run `terraform destroy` instead."
	}
	if e.keeps {
		advice += conditionalUntaint
	} else {
		advice += fmt.Sprintf(" To keep a tainted row, untaint it before applying. Run these commands, %s:\n\n"+untaintCommand+"    terraform apply\n\nThe next apply waits only when the recorded create remains unsettled.", addressHint(e.resourceName))
	}
	diags.AddAttributeWarning(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf("The platform reports %s %q as `%s`. %s %s\n\n%s", e.kind, e.id, e.state, origin, advice, notHeld)))
}

var inFlight = map[string]string{creatingState: "created", updatingState: "updated"}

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
	if !ok || goingAway(state) {
		return existing{}, false
	}
	return existing{kind: kind, resourceName: ResourceName(suffix), target: target, id: id, state: state}, true
}

func appendAsWarnings(diags *diag.Diagnostics, checked diag.Diagnostics) {
	for _, d := range checked {
		if d.Severity() != diag.SeverityError {
			diags.Append(d)
			continue
		}
		if attributed, ok := d.(diag.DiagnosticWithPath); ok {
			diags.AddAttributeWarning(attributed.Path(), d.Summary(), d.Detail())
		} else {
			diags.AddWarning(d.Summary(), d.Detail())
		}
	}
}

type ownedCreateAdvice func(diags *diag.Diagnostics, id, importID string, asError bool)

type ownedCreate struct {
	id, owner, importID, token, state string
	found, platformOwned              bool
	advise                            ownedCreateAdvice
}

type ownedBy func(ctx context.Context, target clusterTarget, id string) ownedCreate

type ownedKind struct {
	kind, resourceName, attribute   string
	configuredToken, allowUnknownID bool
	matchingTokenAdvice             string
	derivedID                       string
	requireImport                   bool
}

func refuseOwnedCreate(ctx context.Context, meta *Meta, k ownedKind, read ownedBy,
	req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() || resp.Plan.Raw.IsNull() {
		return
	}
	target, id, ok := plannedTargetWithUnknownID(ctx, meta, resp.Plan, k.allowUnknownID)
	if !ok {
		return
	}
	found := read(ctx, target, id)
	if !found.found || goingAway(found.state) {
		return
	}
	if found.platformOwned {
		refusePlatformOwnedCreate(&resp.Diagnostics, k, id, found)
		return
	}
	if k.checkDerivedID(meta, id, found.id, &resp.Diagnostics) {
		return
	}
	durableToken, done := k.checkConfiguredOwnedToken(ctx, id, found.token, req.Config, &resp.Diagnostics)
	if done {
		return
	}
	if found.advise != nil {
		found.advise(&resp.Diagnostics, found.id, found.importID, false)
		return
	}
	existing{kind: k.kind, resourceName: k.resourceName, id: id}.warnImportRecovery(
		&resp.Diagnostics, found.importID, durableToken)
}

func refusePlatformOwnedCreate(ds *diag.Diagnostics, k ownedKind, id string, found ownedCreate) {
	ds.AddAttributeError(path.Root("id"),
		fmt.Sprintf("The %s %q is owned by the platform", k.kind, id),
		redactDiagnosticText(fmt.Sprintf("The platform reports %s %q with `%s` %q, so the platform provisioned "+
			"it, and the tenant API rejects any write to it or delete of it. This plan would create it, which "+
			"fails on the taken id. A destroy-first replacement could remove the %s from state first. "+
			"A create-before-destroy replacement would try the taken ID first. The plan was refused and nothing was sent.\n\n"+
			"If this state holds it, as it does for `terraform apply -replace=<address>`, apply without `-replace`. If it "+
			"doesn't, import it, %s:\n\n"+
			"    terraform import <address> %s\n\n"+
			"Otherwise choose another `id`. `terraform destroy` runs this plan first, so it's refused too while "+
			"this state doesn't hold the %s. Check ownership before making changes.",
			aKindMidSentence(k.kind), id, k.attribute, found.owner, k.kind, addressHint(k.resourceName), found.importID, k.kind)))
}

// checkDerivedID warns about an object found under the ID derived from
// create_token. It reports done when the plan needs no further check.
func (k ownedKind) checkDerivedID(meta *Meta, id, foundID string, ds *diag.Diagnostics) (done bool) {
	if id == "" || id != k.derivedID {
		return false
	}
	if meta.heldPlans.reuses(id) {
		return true
	}
	if foundID != "" && foundID != id {
		return false
	}
	warnDerivedCreateExists(ds, id, k.requireImport)
	return k.requireImport
}

func (k ownedKind) checkConfiguredOwnedToken(ctx context.Context, id, token string,
	config tfsdk.Config, ds *diag.Diagnostics) (durable, done bool) {
	if !k.configuredToken {
		return false, false
	}
	configured := configuredCreateToken(ctx, config, ds)
	if ds.HasError() || configured.IsUnknown() {
		return false, true
	}
	if matchesCreateToken(configured.ValueString(), token) {
		warnOwnedTokenMatch(ds, k, id)
		return false, true
	}
	return !configured.IsNull(), false
}

func warnDerivedCreateExists(ds *diag.Diagnostics, id string, requireImport bool) {
	action := fmt.Sprintf("Applying with the same `create_token` will try to adopt %q, as it would after an interrupted create.", id)
	if requireImport {
		action = fmt.Sprintf("Applying with the same `create_token` will ask you to import %q, including after an interrupted create.", id)
	}
	ds.AddAttributeWarning(path.Root("id"), "An object already exists at the derived ID",
		action+" If you intend to replace it with refresh skipped, change `create_token` instead. "+
			"This includes a tainted resource, `-replace` and `create_before_destroy`.")
}

func warnIfDerivedCreateExists[B any](ctx context.Context, ds *diag.Diagnostics, id string, read stateRead[B]) {
	got, _, _, err := read(ctx)
	if got != nil && err == nil {
		warnDerivedCreateExists(ds, id, true)
	}
}

func warnOwnedTokenMatch(ds *diag.Diagnostics, k ownedKind, id string) {
	if k.matchingTokenAdvice != "" {
		ds.AddAttributeWarning(path.Root("id"), redactDiagnosticText(fmt.Sprintf("The %s %q matches the configured create token", k.kind, id)),
			k.matchingTokenAdvice)
	}
}
