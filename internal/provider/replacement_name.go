package provider

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// replacementMark is what the plan of a create leaves in private data for the
// delete half of a replacement. That half sees the old row only, so without the
// mark it would delete an object for a create that is refused afterwards.
type replacementMark struct {
	Region  string `json:"region,omitempty"`
	Project string `json:"project,omitempty"`
	Parent  string `json:"parent,omitempty"`
	// ID is "" for a create that makes up its own name.
	ID string `json:"id,omitempty"`
	// Needs records the additional platform requirements returned by needs.
	Needs string `json:"needs,omitempty"`
	// ParentCreated is set when this plan creates the destination network.
	ParentCreated bool `json:"parent_created,omitempty"`
	// UID, Token, and Failed describe the object that the plan found under the
	// name. Token is the digest of its create token.
	UID    string `json:"uid,omitempty"`
	Token  string `json:"token,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	// Settings is the digest of what the plan compared, and Users is set if the
	// SSH users are part of it.
	Settings string `json:"settings,omitempty"`
	Users    bool   `json:"users,omitempty"`
	// Releases has the pool of each host that the takeover releases.
	Releases map[string]string `json:"releases,omitempty"`
	// Refused is why the create doesn't take that object over.
	Refused createRefusal `json:"refused"`
	// Unfit is why the platform would refuse the create itself.
	Unfit createRefusal `json:"unfit,omitzero"`
}

var replacementKey = privateKey[replacementMark]{"replacement", "the name of the new object"}

func (m replacementMark) at(resourceType string) plannedID {
	return plannedID{kind: resourceType, region: m.Region, project: m.Project, parent: m.Parent, id: m.ID}
}

// describes reports whether the plan already judged the object as it is now.
func (m replacementMark) describes(live createLookup) bool {
	return live.uid != "" && live.uid == m.UID && tokenDigest(live.token) == m.Token && (live.state == failedState) == m.Failed
}

// createRefusal is what the user reads about a create that can't work.
type createRefusal struct {
	Summary string `json:"summary,omitempty"`
	Detail  string `json:"detail,omitempty"`
}

func (r createRefusal) none() bool { return r.Summary == "" }

// nameView looks at the names of a kind whose objects can be in the way of a
// create.
type nameView struct {
	addressedKind

	meta *Meta
	kind string
	// tagged is set for a kind whose objects carry the create token.
	tagged bool
	// ownedBy is the attribute that shows an object the platform made, and
	// ownedValue its value there, or "" for any.
	ownedBy, ownedValue string
	importID            func(plannedID) string
	look                func(ctx context.Context, at plannedID) createLookup
	// free waits until an object that is being deleted is gone.
	free func(ctx context.Context, at plannedID) error
	// needs records the requirements beyond the object's ID.
	needs func(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, next plannedID) string
	// blocked finds an object with a different name that prevents creation.
	// own identifies the object being replaced.
	blocked func(ctx context.Context, next, own plannedID, needs string) (createRefusal, error)
	// unmet says why the platform wouldn't make the object, whatever its name.
	unmet func(ctx context.Context, next plannedID, needs string) (createRefusal, error)
	// unfit says why the platform would refuse a create with this configuration.
	unfit func(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) createRefusal
	// unmetAtApply checks requirements only before the replacement deletes the old object.
	unmetAtApply func(ctx context.Context, next plannedID, needs string) (createRefusal, error)
	parentCheck  *replacementParent
	// takeover reports why the provider can't adopt an object even when the
	// configuration establishes ownership. It returns false if the
	// comparison is incomplete.
	takeover     func(ctx context.Context, p *plannedCreate, at plannedID, live createLookup) (why diag.Diagnostics, compared bool)
	planTakeover func(context.Context, *plannedCreate, createLookup, *resource.ModifyPlanResponse)
	// settings is the digest of what takeover compared, as the object has it now.
	settings func(ctx context.Context, at plannedID, live createLookup, users bool) (string, error)
	// unreleasable says why the takeover couldn't release these hosts now.
	unreleasable func(ctx context.Context, at plannedID, live createLookup, hosts map[string]string) (createRefusal, error)
	// settling reports an object that's still changing.
	settling func(live createLookup) bool
}

func viewNames[B any](k addressedKind, meta *Meta, states stateKind[B], read func(plannedID) stateRead[B],
	see func(at plannedID, got *B) createLookup) nameView {
	return nameView{
		addressedKind: k, meta: meta, kind: states.name,
		importID: func(at plannedID) string {
			if at.parent != "" {
				return nestedScopedImportID(at.target(), at.parent)(at.id)
			}
			return scopedImportID(at.target())(at.id)
		},
		look: func(ctx context.Context, at plannedID) createLookup {
			return lookupCreate(ctx, read(at), func(got *B) createLookup {
				live := see(at, got)
				live.object = got
				return live
			})
		},
		free: func(ctx context.Context, at plannedID) error {
			return states.awaitNameFree(ctx, meta.Wait, read(at))
		},
	}
}

func (id plannedID) target() clusterTarget {
	return clusterTarget{region: id.region, project: id.project}
}

// under reads a name for warnOwnedCreate.
func (v nameView) under(parent string) ownedBy {
	return func(ctx context.Context, target clusterTarget, id string) ownedCreate {
		at := plannedID{kind: v.resourceType, region: target.region, project: target.project, parent: parent, id: id}
		live := v.look(ctx, at)
		if !live.found {
			return ownedCreate{}
		}
		return ownedCreate{id: id, uid: live.uid, found: true, owner: live.owner, importID: v.importID(at), token: live.token, state: live.state, object: live.object}
	}
}

// plan marks the plan of a create, and warns in the first plan of a
// replacement. Terraform plans a replacement twice and drops the warnings of
// the second plan. An error here would stop `terraform destroy`, which plans
// the configuration first.
func (v nameView) plan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) {
	if v.meta == nil || v.meta.Client == nil || resp.Diagnostics.HasError() {
		return
	}
	// A refused replacement leaves a marker in state. Clear it before planning
	// a plain delete.
	resp.Diagnostics.Append(replacementKey.clear(ctx, resp.Private)...)
	switch {
	case resp.Plan.Raw.IsNull():
	case req.State.Raw.IsNull():
		v.mark(ctx, req, resp, seen)
	default:
		v.warnReplacement(ctx, req, resp)
	}
}

func (v nameView) mark(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) {
	next, known := v.plannedIn(ctx, v.meta, resp.Plan)
	if !known {
		if !unnamedCreate(ctx, req.Config, &resp.Diagnostics) {
			return // The name is unknown until apply, so the lookup must wait.
		}
		if next, known = v.placeIn(ctx, v.meta, resp.Plan.GetAttribute); !known {
			next = plannedID{}
		}
	}
	mark := replacementMark{Region: next.region, Project: next.project, Parent: next.parent, ID: next.id, ParentCreated: v.createsParent(next)}
	if known {
		mark.Needs = v.needsOf(ctx, resp.Plan, req.Config, next)
	}
	if v.unfit != nil {
		mark.Unfit = v.unfit(ctx, resp.Plan, req.Config)
	}
	if seen.live.found {
		v.judge(ctx, &mark, req, resp, seen)
	}
	resp.Diagnostics.Append(replacementKey.set(ctx, resp.Private, mark)...)
}

// judge writes into the mark what the plan found, and whether the create takes
// it over.
func (v nameView) judge(ctx context.Context, mark *replacementMark, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate) {
	live := seen.live
	mark.Refused = v.refusal(seen, keepsFailed(ctx, resp.Plan))
	if mark.Refused.none() {
		// Without a UID the mark describes nothing, so the delete half refuses.
		p := &plannedCreate{plan: resp.Plan, config: req.Config}
		why, compared := v.differs(ctx, p, mark.at(v.resourceType), live)
		if why.none() && v.planTakeover != nil {
			v.planTakeover(ctx, p, live, resp)
		}
		if !compared {
			return
		}
		if mark.Refused = why; !why.none() {
			resp.Diagnostics.AddAttributeWarning(path.Root("id"), why.Summary,
				redactDiagnosticText(cmp.Or(missingUpgradePoolWarning(why.Detail), "Apply refuses this create and sends nothing.\n\n"+why.Detail)))
		}
		digest, err := v.settings(ctx, mark.at(v.resourceType), live, p.users)
		if err != nil {
			return
		}
		mark.Settings, mark.Users, mark.Releases = digest, p.users, p.releases
	}
	mark.UID, mark.Token, mark.Failed = live.uid, tokenDigest(live.token), live.state == failedState
}

// differs reports why the create can't adopt the object at the requested name.
// It returns false if it can't compare the object with the configuration.
func (v nameView) differs(ctx context.Context, p *plannedCreate, at plannedID, live createLookup) (createRefusal, bool) {
	ds, compared := v.takeover(ctx, p, at, live)
	return refusalOf(ds), compared
}

// refusalOf puts all errors into one refusal.
func refusalOf(ds diag.Diagnostics) createRefusal {
	var why createRefusal
	for _, d := range ds.Errors() {
		if why.none() {
			why.Summary = d.Summary()
		}
		why.Detail = strings.TrimPrefix(why.Detail+"\n\n"+d.Detail(), "\n\n")
	}
	return why
}

// unnamedCreate reports a configuration with neither `id` nor `create_token`.
// The create then makes up a random ID, which no plan can know.
func unnamedCreate(ctx context.Context, config tfsdk.Config, ds *diag.Diagnostics) bool {
	return configuredID(ctx, config, ds).IsNull() && configuredCreateToken(ctx, config, ds).IsNull() && !ds.HasError()
}

func configuredID(ctx context.Context, config tfsdk.Config, ds *diag.Diagnostics) types.String {
	id := types.StringNull()
	if config.Schema != nil && !config.Raw.IsNull() {
		ds.Append(config.GetAttribute(ctx, path.Root("id"), &id)...)
	}
	return id
}

// plannedString is the planned value of an attribute, or "" if the kind doesn't
// have it or the plan doesn't know it.
func plannedString(ctx context.Context, plan tfsdk.Plan, name string) string {
	if plan.Schema.GetAttributes()[name] == nil {
		return ""
	}
	value, _ := knownPlanString(ctx, plan, name)
	return value
}

// keepsFailed reports `on_failed = "keep"`, which records a failed object.
func keepsFailed(ctx context.Context, plan tfsdk.Plan) bool {
	return plannedString(ctx, plan, onFailedAttribute) == failedKept
}

// refusal gives the reason a create rejected an existing object, if any.
func (v nameView) refusal(s seenCreate, keepsFailed bool) createRefusal {
	id, live := s.key.id, s.live
	if live.owner != "" {
		summary, detail := platformOwned(v.kind, live, id, s.importID)
		return createRefusal{summary, detail}
	}
	if s.undecided {
		return v.taken(id, fmt.Sprintf("The platform reports it as `%s`. The plan doesn't know `create_token` or `adopt_uid` yet, "+
			"so nothing shows that this %s is the configuration's own. Plan again once both are known.", live.state, v.kind))
	}
	proof, cannot := s.key.provenance(v.kind, id, live)
	switch {
	case proof == "":
		return v.taken(id, fmt.Sprintf("The platform reports it as `%s`, and %s.\n\n%s", live.state, cannot, notOursAdvice(v.kind, s.key, live)))
	case live.state == failedState && !keepsFailed:
		return createRefusal{fmt.Sprintf("The %s %q has failed", v.kind, id), fmt.Sprintf("The platform reports it as `%s`, and %s. "+
			"A create doesn't take over a failed %s. Delete it on the platform, or choose another `id`.", failedState, proof, v.kind)}
	}
	return createRefusal{}
}

func (v nameView) taken(id, detail string) createRefusal {
	return createRefusal{fmt.Sprintf("%s named %q already exists", aKind(v.kind), id), detail}
}

// warnReplacement looks under the new name while the plan still has the row.
func (v nameView) warnReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if replacing, known := plannedReplacements(ctx, req, resp); known && len(replacing) == 0 {
		return
	}
	own, had := v.idIn(ctx, v.meta, req.State.GetAttribute)
	next, known := v.renamed(ctx, req, resp)
	if !had || !known {
		return
	}
	live, occupied := v.replacementOccupant(ctx, req, resp, own, next)
	if !occupied {
		return
	}
	derived := matchesDerivedPlanID(ctx, req.Config, next.target(), v.resourceType, next.id)
	key, decided := plannedKey(createsFrom(ctx, v.meta, req), req.Config, next.id, derived, v.tagged, &resp.Diagnostics)
	why := v.refusal(seenCreate{key: key, undecided: !decided, live: live, importID: v.importID(next)}, keepsFailed(ctx, resp.Plan))
	p := &plannedCreate{plan: resp.Plan, config: req.Config, first: true}
	compared := true
	if why.none() {
		why, compared = v.differs(ctx, p, next, live)
	}
	if !why.none() {
		v.warn(own, why, &resp.Diagnostics)
		return
	}
	if !compared {
		resp.Diagnostics.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Could not compare the %s %q with the configuration", v.kind, next.id),
			redactDiagnosticText(fmt.Sprintf("This plan replaces the %s %q by %q, which already exists. The platform reports it as `%s`. "+
				"This plan can't tell whether it fits, because it's still changing or a setting isn't known yet. "+
				"Unless `create_before_destroy` is set, apply refuses the replacement, sends nothing and keeps the row. "+
				"Plan again once %q is ready and every setting is known.", v.kind, own.id, next.id, live.state, next.id)))
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q already exists", v.kind, next.id),
		redactDiagnosticText(fmt.Sprintf("This plan replaces the %s %q. Apply deletes that one first, unless `create_before_destroy` is set. "+
			"It can then take over %q instead of creating one, because %s. "+
			"If this plan also destroys or replaces %q at another address, don't apply it. That object can then be deleted with its data and created again. "+
			"Give each object back its earlier address, or take that other address out of the state, and plan again:\n\n"+
			"    terraform state rm '<other address>'\n\n"+
			"A `moved` block doesn't help here, because this address already has a row in the state.\n\n"+
			"If another address keeps %q, don't apply this plan either. That address can be under another provider alias, which this plan can't see. "+
			"Both would manage one object, and removing or replacing one of them later can delete it without another warning. "+
			"Before you apply, give this resource back its earlier `id` and `create_token`, or new ones that no other address uses, and remove `adopt_uid`.",
			v.kind, own.id, next.id, key.proves(next.id, live), next.id, next.id)))
	if v.planTakeover != nil {
		v.planTakeover(ctx, p, live, resp)
	}
}

// replacementOccupant warns about unmet requirements when there's no object to take over.
func (v nameView) replacementOccupant(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own, next plannedID) (createLookup, bool) {
	if why := v.plannedParentUnmet(ctx, next, own); !why.none() {
		v.warn(own, why, &resp.Diagnostics)
		return createLookup{}, false
	}
	needs := v.needsOf(ctx, resp.Plan, req.Config, next)
	if why, err := v.blockedBy(ctx, next, own, needs); err == nil && !why.none() {
		v.warn(own, why, &resp.Diagnostics)
		return createLookup{}, false
	}
	live := createLookup{}
	if next.id != "" && next != own {
		if live = v.look(ctx, next); live.failed() {
			return createLookup{}, false
		}
	}
	if !live.found || goingAway(live.state) || live.uid == rowUID(ctx, req, &resp.Diagnostics) {
		if why, err := v.unmetBy(ctx, next, needs); err == nil && !why.none() {
			v.warn(own, why, &resp.Diagnostics)
		}
		return createLookup{}, false
	}
	return live, true
}

// plannedParentUnmet is what the new object's parent lacks. It's empty if this
// plan creates the parent, or if the parent can't be read.
func (v nameView) plannedParentUnmet(ctx context.Context, next, own plannedID) createRefusal {
	if v.createsParent(next) || v.pendingParentOwner(next) {
		return createRefusal{}
	}
	why, err := v.unmetParent(ctx, next, own)
	if err != nil {
		return createRefusal{}
	}
	return why
}

func (v nameView) needsOf(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config, next plannedID) string {
	if v.needs == nil {
		return ""
	}
	return v.needs(ctx, plan, config, next)
}

func (v nameView) blockedBy(ctx context.Context, next, own plannedID, needs string) (createRefusal, error) {
	if v.blocked == nil || needs == "" {
		return createRefusal{}, nil
	}
	return v.blocked(ctx, next, own, needs)
}

func (v nameView) unmetBy(ctx context.Context, next plannedID, needs string) (createRefusal, error) {
	if v.unmet == nil || needs == "" {
		return createRefusal{}, nil
	}
	return v.unmet(ctx, next, needs)
}

func (v nameView) warn(own plannedID, why createRefusal, ds *diag.Diagnostics) {
	ds.AddAttributeWarning(path.Root("id"), why.Summary, redactDiagnosticText(fmt.Sprintf(
		"This plan replaces the %s %q. Apply refuses that, sends nothing and keeps the row.\n\n%s", v.kind, own.id, why.Detail)))
}

// renamed is the name that a replacement of the row creates. Terraform keeps
// the ID of a row whose configuration leaves it out, and only the second plan
// derives another one.
func (v nameView) renamed(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) (plannedID, bool) {
	next, known := v.plannedIn(ctx, v.meta, resp.Plan)
	if !known || !configuredID(ctx, req.Config, &resp.Diagnostics).IsNull() {
		return next, known
	}
	if unnamedCreate(ctx, req.Config, &resp.Diagnostics) {
		next.id = ""
		return next, true
	}
	token := configuredCreateToken(ctx, req.Config, &resp.Diagnostics).ValueString()
	next.id = derivedIDScope{next.target(), v.resourceType}.derive(token)
	return next, token != ""
}

// stops reports the delete half of a replacement whose create would be
// refused. It then sends nothing, and the row stays.
func (v nameView) stops(ctx context.Context, req resource.DeleteRequest, ds *diag.Diagnostics) bool {
	mark, replacing := replacementKey.get(ctx, req.Private)
	if !replacing {
		return false
	}
	next := mark.at(v.resourceType)
	own, _ := v.idIn(ctx, v.meta, req.State.GetAttribute)
	owner, platforms := "", false
	if v.ownedBy != "" {
		owner, platforms = platformOwner(ctx, v.ownedBy, v.ownedValue, req.State)
	}
	if platforms && (next == own || mark.ID == "") {
		// The tenant can neither delete it nor create it again.
		summary, detail := platformOwned(v.kind, createLookup{owner: owner, ownedBy: v.ownedBy}, own.id, v.importID(own))
		v.refuse(own, createRefusal{summary, detail}, ds)
		return true
	}
	held := rowUIDOf(ctx, req)
	changed, err := v.recovered(ctx, mark, held)
	if err == nil && !changed.none() {
		ds.AddError(changed.Summary, changed.Detail)
		return true
	}
	var why createRefusal
	if err == nil {
		why, err = v.inTheWay(ctx, mark, own, held)
	}
	switch {
	case err != nil:
		addAdvisedError(ds, fmt.Sprintf("Could not check whether the %s can be replaced", v.kind), fmt.Sprintf(
			"This replacement checks what the new %[1]s needs before it deletes the %[1]s %[2]q. Nothing was sent, and the row stays in state.", v.kind, own.id), err)
	case !why.none():
		v.refuse(own, why, ds)
	}
	return err != nil || !why.none()
}

// inTheWay is why the create half would be refused, as the platform is now.
func (v nameView) inTheWay(ctx context.Context, mark replacementMark, own plannedID, held string) (createRefusal, error) {
	next := mark.at(v.resourceType)
	if !mark.ParentCreated {
		if why, err := v.unmetParent(ctx, next, own); err != nil || !why.none() {
			return why, err
		}
	}
	why, err := v.blockedBy(ctx, next, own, mark.Needs)
	takesOver := false
	if err == nil && why.none() && next.id != "" && next != own {
		takesOver, why, err = v.occupied(ctx, mark, held)
	}
	if err != nil || !why.none() || takesOver {
		return why, err
	}
	return v.cannotCreate(ctx, mark, next)
}

// cannotCreate is why the platform wouldn't make the new object, whatever has
// its name.
func (v nameView) cannotCreate(ctx context.Context, mark replacementMark, next plannedID) (createRefusal, error) {
	if !mark.Unfit.none() {
		return mark.Unfit, nil
	}
	if v.unmetAtApply != nil && mark.Needs != "" {
		if why, err := v.unmetAtApply(ctx, next, mark.Needs); err != nil || !why.none() {
			return why, err
		}
	}
	return v.unmetBy(ctx, next, mark.Needs)
}

// recovered refuses to delete the row's own object if the plan saw it failed
// and it has come back since. held is the row's UID.
func (v nameView) recovered(ctx context.Context, mark replacementMark, held string) (createRefusal, error) {
	if !mark.Failed || held == "" || mark.UID != held {
		return createRefusal{}, nil
	}
	next := mark.at(v.resourceType)
	live := v.look(ctx, next)
	switch {
	case live.failed():
		return createRefusal{}, lookupError(live)
	case !live.found, live.uid != held, live.state == failedState, goingAway(live.state):
		return createRefusal{}, nil
	}
	return createRefusal{fmt.Sprintf("The %s %q isn't `failed` any more", v.kind, next.id),
		fmt.Sprintf("The platform reports it as `%s`, so it changed since the plan. Nothing was deleted, and the row stays in state. Plan again before deleting it.", live.state)}, nil
}

// occupied rechecks the destination name immediately before deletion. held is
// the original object's UID. The same object can appear at the destination
// because a project's name excludes its region. there is false when creation
// is required, even if the plan previously found an object.
func (v nameView) occupied(ctx context.Context, mark replacementMark, held string) (there bool, why createRefusal, err error) {
	next := mark.at(v.resourceType)
	live := v.look(ctx, next)
	for live.found && !live.failed() && goingAway(live.state) && live.uid != held {
		if err = v.free(ctx, next); err != nil {
			return false, createRefusal{}, err
		}
		live = v.look(ctx, next)
	}
	switch {
	case live.failed():
		return false, createRefusal{}, lookupError(live)
	case !live.found, held != "" && live.uid == held:
		return false, createRefusal{}, nil
	case !mark.describes(live):
		return true, v.unjudged(next.id, live), nil
	case !mark.Refused.none():
		return true, mark.Refused, nil
	case v.settling(live):
		return true, v.unjudged(next.id, live), nil
	}
	now, err := v.settings(ctx, next, live, mark.Users)
	if err != nil {
		return true, createRefusal{}, err
	}
	if now != mark.Settings {
		return true, v.unjudged(next.id, live), nil
	}
	why, err = v.checkReleases(ctx, next, live, mark.Releases)
	return true, why, err
}

func (v nameView) checkReleases(ctx context.Context, next plannedID, live createLookup, hosts map[string]string) (createRefusal, error) {
	if v.unreleasable == nil || len(hosts) == 0 {
		return createRefusal{}, nil
	}
	return v.unreleasable(ctx, next, live, hosts)
}

// unjudged refuses an object that the plan didn't compare as it is now.
func (v nameView) unjudged(id string, live createLookup) createRefusal {
	return v.taken(id, fmt.Sprintf("The platform reports it as `%s`. It changed after the plan, or the plan couldn't compare it with the configuration. "+
		"Once it's ready, plan again to see what this configuration can do with it.", live.state))
}

func (v nameView) refuse(own plannedID, why createRefusal, ds *diag.Diagnostics) {
	ds.AddError(why.Summary, redactDiagnosticText(fmt.Sprintf("This replacement would delete the %s %q for a create that can't work. "+
		"So nothing was sent, and the row stays in state.\n\n%s", v.kind, own.id, why.Detail)))
}

func rowUIDOf(ctx context.Context, req resource.DeleteRequest) string {
	var public types.String
	if req.State.GetAttribute(ctx, path.Root("uid"), &public).HasError() {
		return heldUID(ctx, req.Private)
	}
	return cmp.Or(heldUID(ctx, req.Private), public.ValueString())
}

type replacementParent struct {
	kind   string
	lookup func(context.Context, plannedID) createLookup
	// resourceType identifies the resource that can create this parent by ID.
	resourceType string
	// pendingOwner suppresses a plan warning while a VPC owner is being created.
	pendingOwner func(clusterTarget) bool
}

func (v nameView) createsParent(next plannedID) bool {
	p := v.parentCheck
	if p == nil || p.resourceType == "" {
		return false
	}
	return v.meta.plannedIDs.creates(plannedID{
		kind: p.resourceType, region: next.region, project: next.project, id: next.parent,
	})
}

func (v nameView) pendingParentOwner(next plannedID) bool {
	p := v.parentCheck
	return p != nil && p.pendingOwner != nil && p.pendingOwner(next.target())
}

func (v nameView) unmetParent(ctx context.Context, next, own plannedID) (createRefusal, error) {
	p := v.parentCheck
	if p == nil || next.parent == "" || next.parent == own.parent && next.target() == own.target() {
		return createRefusal{}, nil
	}
	live := p.lookup(ctx, next)
	if live.failed() {
		return createRefusal{}, lookupError(live)
	}
	if live.found && !goingAway(live.state) {
		return createRefusal{}, nil
	}
	problem := "does not exist"
	if live.found {
		problem = "is being deleted"
	}
	return createRefusal{
		Summary: "Destination " + p.kind + " not found",
		Detail: fmt.Sprintf("The %s %q %s in project %q of region %q. Create the %s or fix its ID, then apply again.",
			p.kind, next.parent, problem, next.project, next.region, p.kind),
	}, nil
}
