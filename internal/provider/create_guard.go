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

func derivableIDAttribute(description string) schema.StringAttribute {
	return schema.StringAttribute{
		Optional:            true,
		Computed:            true,
		MarkdownDescription: description + " With neither, the provider makes one up, `tf-` and 20 hex digits, which is known after apply.",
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
	kind      string
	target    clusterTarget
	id, state string
	key       createKey
	live      createLookup

	keeps bool
}

// A warning, because a refusal would stop `terraform destroy`, which runs this plan first.
func (e existing) warnReusedID(diags *diag.Diagnostics) {
	diags.AddAttributeWarning(path.Root("id"),
		fmt.Sprintf("Another %s has the name %q", e.kind, e.id),
		redactDiagnosticText(fmt.Sprintf("The platform's %s %q is another one, now `%s`. The refresh dropped the row "+
			"of the one this state had, so `terraform destroy` has nothing to delete. With this name still taken, "+
			"`terraform apply` is refused when it plans again, and sends nothing. %s", e.kind, e.id, e.state, notOursAdvice(e.kind, e.key, e.live))))
}

func (e existing) cannotProve() string {
	_, cannot := e.key.provenance(e.kind, e.id, e.live)
	return cannot
}

func (e existing) replacementAdvice() string {
	if e.keeps {
		return unattendedTaintCaveat + e.keepFailed()
	}
	return taintCaveat + e.keepFailed()
}

// keepFailed warns that `terraform untaint` alone won't prevent replacement
// when the provider confirms that creation failed.
func (e existing) keepFailed() string {
	switch {
	case e.state != failedState:
		return ""
	case e.kind == nameCluster:
		return " The cluster has failed, so set `on_failed = \"keep\"` before you untaint it. Otherwise the next plan can still replace it."
	}
	return " If its create is what failed, the next plan replaces it also after an untaint."
}

func (e existing) warnUnownedReplacement(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("%s named %q already exists", aKind(e.kind), e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
	diags.AddAttributeWarning(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"It's `%s`, and nothing shows that this configuration created it: %s.\n\n%s\n\n%s", e.state, e.cannotProve(), notOursAdvice(e.kind, e.key, e.live), e.replacementAdvice())))
}

func (e existing) warnTokenMismatch(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("Cluster %q has a different create token", e.id)
	if e.live.token == "" {
		summary = fmt.Sprintf("Cluster %q has no create token", e.id)
	}
	diags.AddAttributeWarning(path.Root("id"), summary,
		redactDiagnosticText(fmt.Sprintf("It's `%s`, and the apply doesn't take it over, because its token isn't the configured one.\n\n%s\n\n%s",
			e.state, notOursAdvice(e.kind, e.key, e.live), e.replacementAdvice())))
}

func (e existing) warnTokenMatch(diags *diag.Diagnostics) {
	summary, proof := fmt.Sprintf("The %s %q exists from an earlier apply", e.kind, e.id), "its create token matches"
	if e.key.adopts(e.live.uid, e.live.token) && !matchesCreateToken(e.key.token, e.live.token) {
		summary, proof = fmt.Sprintf("The %s %q has the UID in `adopt_uid`", e.kind, e.id), "its UID is the one in `adopt_uid`"
	}
	diags.AddAttributeWarning(path.Root("id"), summary,
		redactDiagnosticText(fmt.Sprintf("It's `%s`. This apply takes it over, because %s. %s\n\n%s\n\n%s", e.state, proof, nothingToDo,
			movedAdvice(e.kind, e.key.from.needsStateRM(e.live.uid)), unattendedTaintCaveat)))
}

func refuseClaimInput(ds *diag.Diagnostics, kind string, at path.Path, detail string) {
	ds.AddAttributeError(at, "Cannot confirm a create-only setting on the claimed "+kind,
		detail+" The provider cannot change this setting in place. Restore the original settings and apply with the same create token or `adopt_uid`. Nothing was changed or recorded in state.")
}

func warnClaimRetry(ds *diag.Diagnostics) {
	ds.AddWarning("Retry with the same configuration", "No state was recorded. Apply again with the same create token or `adopt_uid`.")
}

func (e existing) warnReplacing(diags *diag.Diagnostics) {
	summary := fmt.Sprintf("The %s %q already exists", e.kind, e.id)
	if verb, busy := inFlight[e.state]; busy {
		summary = fmt.Sprintf("The %s %q is still being %s", e.kind, e.id, verb)
	}
	advice := e.replacementAdvice()
	if e.state == failedState {
		advice += " Its delete can fail the way its create did. To only remove it, run `terraform destroy` instead."
	}
	diags.AddAttributeWarning(path.Root("id"), summary, redactDiagnosticText(fmt.Sprintf(
		"It's `%s`, and nothing shows that this configuration created it: %s.\n\n%s\n\n%s", e.state, e.cannotProve(), notOursAdvice(e.kind, e.key, e.live), advice)))
}

var inFlight = map[string]string{creatingState: "created", updatingState: "updated"}

func readPlanned(ctx context.Context, meta *Meta, plan tfsdk.Plan, kind string,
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
	return existing{kind: kind, target: target, id: id, state: state}, true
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

type ownedCreateAdvice func(diags *diag.Diagnostics, key createKey, found ownedCreate, asError bool)

type ownedCreate struct {
	id, uid, owner, importID, token, state string
	found                                  bool
	advise                                 ownedCreateAdvice
	object                                 any
	// tags are set for a kind whose tags the API can't change.
	tags map[string]string
	// taken adds what a takeover of this object does beside ownedKind.takes. It
	// runs only if the configuration proves the object and it hasn't failed.
	taken func(diags *diag.Diagnostics)
}

type ownedBy func(ctx context.Context, target clusterTarget, id string) ownedCreate

type ownedKind struct {
	kind, attribute string
	allowUnknownID  bool
	// takes says what a takeover does with this kind.
	takes     string
	derivedID string
}

// warnOwnedCreate says what apply does with the object under a create's name.
func warnOwnedCreate(ctx context.Context, meta *Meta, k ownedKind, read ownedBy,
	req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (seen seenCreate) {
	if !isCreatePlan(req, resp) {
		return seen
	}
	ctx = createsFrom(ctx, meta, req)
	target, id, ok := plannedTargetWithUnknownID(ctx, meta, resp.Plan, k.allowUnknownID)
	if !ok {
		return seen
	}
	found := read(ctx, target, id)
	if !found.found || goingAway(found.state) {
		return seen
	}
	key, known := plannedKey(ctx, req.Config, id, id != "" && id == k.derivedID, true, &resp.Diagnostics)
	live := createLookup{found: true, uid: found.uid, token: found.token, state: found.state, owner: found.owner, ownedBy: k.attribute, object: found.object}
	if found.id == id {
		seen = seenCreate{key: key, undecided: !known, live: live, importID: found.importID}
	}
	warnOwnedCreateDecision(k, found, id, key, known, live, &resp.Diagnostics)
	return seen
}

// warnOwnedCreateDecision reports what the planned identity means for the object found.
func warnOwnedCreateDecision(k ownedKind, found ownedCreate, id string, key createKey, known bool, live createLookup, ds *diag.Diagnostics) {
	if !known && found.owner == "" {
		if found.id == id {
			foundObject{kind: k.kind, key: key, live: live}.warnUndecided(ds)
		}
		return
	}
	if found.advise != nil && (found.id != id || key.proves(id, live) == "") {
		found.advise(ds, key, found, false)
		return
	}
	foundObject{kind: k.kind, key: key, live: live, importID: found.importID, takes: k.takes}.warn(ds)
	if found.taken != nil && found.state != failedState && key.proves(id, live) != "" {
		found.taken(ds)
	}
}

// takesOverUnchanged is what the plan says of a kind the API can't update.
func takesOverUnchanged(kind string) string {
	return fmt.Sprintf("Apply takes over the %s if the create token, or the UID in `adopt_uid`, still matches. The API can't change a %s, so apply refuses it "+
		"if one of its settings differs from the configuration.", kind, kind)
}

// planLeftovers names them in the plan of a create.
func (s scopedCreateTarget) planLeftovers(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if resp.Diagnostics.HasError() || !isCreatePlan(req, resp) {
		return
	}
	id, _ := knownPlanString(ctx, resp.Plan, "id")
	s.warnLeftovers(ctx, id, &resp.Diagnostics)
}
