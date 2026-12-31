package provider

import (
	"cmp"
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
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
	// Unknown is set for a configured ID that only the apply knows.
	Unknown bool `json:"unknown,omitempty"`
	// Unnamed is set if the configuration has no `id`, also if the ID comes from
	// the create token.
	Unnamed bool `json:"unnamed,omitempty"`
	// Undecided is set if neither the new ID nor its place is known before the
	// apply. The mark says nothing else then.
	Undecided bool `json:"undecided,omitempty"`
	// Needs records the additional platform requirements returned by needs.
	Needs string `json:"needs,omitempty"`
	// ParentCreated is set when this plan creates the destination network.
	ParentCreated bool `json:"parent_created,omitempty"`
	// UID, Token, and Failed describe the object that the plan found under the
	// name. Token is the digest of its create token.
	UID    string `json:"uid,omitempty"`
	Token  string `json:"token,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	// AliasTokenPlanner identifies the plan that matched the destination's
	// configured token, so the delete can check whether a peer keeps that UID.
	AliasTokenPlanner string `json:"alias_token_planner,omitempty"`
	// Settings is the digest of what the plan compared, and Users is set if the
	// SSH users are part of it.
	Settings string `json:"settings,omitempty"`
	Users    bool   `json:"users,omitempty"`
	// TagKeys is the set of keys in a known tags_all when resource tags are
	// omitted. Nil means the create can learn additional keys at apply.
	TagKeys *[]string `json:"tag_keys,omitempty"`
	// Releases has the pool of each host that the takeover releases.
	Releases map[string]string `json:"releases,omitempty"`
	// Refused is why the create doesn't take that object over.
	Refused createRefusal `json:"refused"`
	// Invalid comes from the resource configuration and also prevents adoption.
	Invalid createRefusal `json:"create_config_refused,omitzero"`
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

// lacks is why a create can't count on an object that it names, as live shows it.
func lacks(target clusterTarget, kind, id string, live createLookup) (createRefusal, error) {
	problem := "does not exist"
	switch {
	case live.failed():
		return createRefusal{}, lookupError(live)
	case live.found && !goingAway(live.state):
		return createRefusal{}, nil
	case live.found:
		problem = "is being deleted"
	}
	return createRefusal{
		Summary: "Destination " + kind + " not found",
		Detail: fmt.Sprintf("The %[1]s %[2]q %[3]s in project %[4]q of region %[5]q. Create the %[1]s or fix its ID, then apply again. "+
			"If this configuration creates the %[1]s, refer to that resource instead of typing the ID, and Terraform creates it before what needs it.",
			kind, id, problem, target.project, target.region),
	}, nil
}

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
	// references are the attributes that name something the new object needs.
	references []string
	// blocked finds an object with a different name that prevents creation.
	// own identifies the object being replaced.
	blocked func(ctx context.Context, next, own plannedID, needs string) (createRefusal, error)
	// unmet says why the platform wouldn't make the object, whatever its name.
	unmet func(ctx context.Context, next plannedID, needs string) (createRefusal, error)
	// unfit says why the platform would refuse a create with this configuration.
	unfit func(ctx context.Context, plan tfsdk.Plan, config tfsdk.Config) createRefusal
	// invalid warns during the first plan and checks the create on the second.
	invalid func(ctx context.Context, req resource.ModifyPlanRequest, plan tfsdk.Plan) createRefusal
	// unmetAtApply takes the place of unmet right before the replacement deletes
	// the old object. It gives what the same apply creates time to appear.
	unmetAtApply func(ctx context.Context, next plannedID, needs string) (createRefusal, error)
	parentCheck  *replacementParent
	// takeover reports why the provider can't adopt an object even when the
	// configuration establishes ownership. It returns false if the
	// comparison is incomplete.
	takeover     func(ctx context.Context, p *plannedCreate, at plannedID, live createLookup) (why diag.Diagnostics, compared bool)
	planTakeover func(context.Context, *plannedCreate, createLookup, *resource.ModifyPlanResponse)
	// settings is the digest of what takeover compared, as the object has it now.
	settings func(ctx context.Context, at plannedID, live createLookup, users bool) (string, error)
	// checkTakeoverState checks the destination's state before deletion.
	checkTakeoverState func(live createLookup) error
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
	_, replacing := replacementKey.get(ctx, req.Private)
	// A refused replacement leaves a marker in state. Clear it before planning
	// a plain delete.
	resp.Diagnostics.Append(replacementKey.clear(ctx, resp.Private)...)
	switch {
	case resp.Plan.Raw.IsNull():
	case req.State.Raw.IsNull():
		warnLateCreateID(ctx, v.kind, req, resp)
		v.mark(ctx, req, resp, seen, replacing)
	default:
		v.warnReplacement(ctx, req, resp)
	}
}

// The create can be refused during apply before the provider can pair it with
// a delete at another address. A random ID has no earlier object to take over.
func warnLateCreateID(ctx context.Context, kind string, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	var id types.String
	if resp.Plan.GetAttribute(ctx, path.Root("id"), &id).HasError() || !id.IsUnknown() || unnamedCreate(ctx, req.Config, &resp.Diagnostics) {
		return
	}
	resp.Diagnostics.AddAttributeWarning(path.Root("id"), "The ID is known only at apply",
		"A delete at another address can still go ahead if this create is refused.\n\n"+elsewhereAdvice(kind, false)+
			" If the move still plans a replacement, set `id` to the existing ID and plan again.")
}

func (v nameView) mark(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate, replacing bool) {
	if why := v.invalidCreate(ctx, req, resp.Plan); !why.none() {
		resp.Diagnostics.Append(replacementKey.set(ctx, resp.Private, replacementMark{Invalid: why})...)
		resp.Diagnostics.AddWarning(why.Summary, why.Detail)
		return
	}
	unnamed := configuredID(ctx, req.Config, &resp.Diagnostics).IsNull()
	next, known := v.plannedIn(ctx, v.meta, resp.Plan)
	later := false
	if !known {
		later = !unnamedCreate(ctx, req.Config, &resp.Diagnostics)
		if next, known = v.placeIn(ctx, v.meta, resp.Plan.GetAttribute); !known {
			if later {
				// Nothing about the new object can be checked. The delete can still
				// see that the platform owns the old one.
				if unnamed {
					resp.Diagnostics.Append(replacementKey.set(ctx, resp.Private, replacementMark{Unnamed: true, Undecided: true})...)
				}
				return
			}
			next = plannedID{}
		}
	}
	mark := replacementMark{Region: next.region, Project: next.project, Parent: next.parent, ID: next.id, Unnamed: unnamed, Unknown: later, ParentCreated: v.createsParent(next)}
	if known {
		mark.Needs = v.needsOf(ctx, resp.Plan, req.Config, next)
	}
	if v.unfit != nil {
		mark.Unfit = v.unfit(ctx, resp.Plan, req.Config)
	}
	if seen.live.found {
		v.judge(ctx, &mark, req, resp, seen, replacing)
		mark.TagKeys = replacementTagKeys(ctx, v.resourceType, req.Config, resp.Plan)
	}
	resp.Diagnostics.Append(replacementKey.set(ctx, resp.Private, mark)...)
}

func (v nameView) invalidCreate(ctx context.Context, req resource.ModifyPlanRequest, plan tfsdk.Plan) createRefusal {
	if v.invalid != nil {
		return v.invalid(ctx, req, plan)
	}
	return createRefusal{}
}

// judge writes into the mark what the plan found, and whether the create takes
// it over.
func (v nameView) judge(ctx context.Context, mark *replacementMark, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, seen seenCreate, replacing bool) {
	live := seen.live
	mark.Refused = v.refusal(seen, keepsFailed(ctx, resp.Plan))
	if mark.Refused.none() {
		// Without a UID the mark describes nothing, so the delete half refuses.
		p := &plannedCreate{plan: resp.Plan, config: req.Config}
		why, compared := v.differs(ctx, p, mark.at(v.resourceType), live)
		if why.none() && v.planTakeover != nil && (!replacing || !v.settling(live)) {
			v.planTakeover(ctx, p, live, resp)
		}
		if !compared {
			return
		}
		if mark.Refused = why; !why.none() {
			detail := cmp.Or(missingUpgradePoolWarning(why.Detail), "Apply refuses this create and sends nothing.\n\n"+why.Detail)
			resp.Diagnostics.AddAttributeWarning(path.Root("id"), why.Summary,
				redactDiagnosticText(detail))
		}
		digest, err := v.settings(ctx, mark.at(v.resourceType), live, p.users)
		if err != nil {
			return
		}
		mark.Settings, mark.Users, mark.Releases = digest, p.users, p.releases
	}
	mark.UID, mark.Token, mark.Failed = live.uid, tokenDigest(live.token), live.state == failedState
	mark.AliasTokenPlanner = aliasReplacementTokenPlanner(ctx, seen)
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
	if !had {
		return
	}
	v.checkReplacementName(ctx, req, resp, own)
	if why := v.invalidCreate(ctx, req, resp.Plan); !why.none() {
		resp.Diagnostics.AddAttributeWarning(path.Root("id"), why.Summary, why.Detail)
	}
}

func (v nameView) checkReplacementName(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own plannedID) {
	next, known := v.renamed(ctx, req, resp)
	if !known {
		if next, known = v.placeIn(ctx, v.meta, resp.Plan.GetAttribute); !known {
			v.warnUnchecked(ctx, req, resp, own)
			return
		}
		next.id = ""
	}
	live, refused := v.replacementOccupant(ctx, req, resp, own, next)
	if live.found && v.meta != nil {
		v.meta.plannedIDs.exists(next)
	}
	if !refused.none() {
		v.warn(own, refused, &resp.Diagnostics)
		return
	}
	if !live.found {
		v.warnUnchecked(ctx, req, resp, own)
		v.warnChangedToken(ctx, req, resp, own, next)
		return
	}
	v.warnFoundReplacement(ctx, req, resp, own, next, live)
}

func (v nameView) warnFoundReplacement(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own, next plannedID, live createLookup) {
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
		v.warnUnsettledReplacement(ctx, resp, own, next, live, p.open)
		return
	}
	token := ""
	if !key.adopts(live.uid, live.token) {
		token = fmt.Sprintf("Use the same `create_token` for the plan and the apply. If it changes and a destroy-first replacement passes the checks, "+
			"the create is refused after %q is deleted.\n\n", own.id)
	}
	resp.Diagnostics.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q already exists", v.kind, next.id),
		redactDiagnosticText(fmt.Sprintf("Unless `create_before_destroy` is set, apply checks the destination first. "+
			"If the checks fail, apply stops and keeps the original object in state. "+
			"If the checks pass, apply deletes the %s %q first. "+
			"It then takes over %q instead of creating one, because %s.\n\n%s"+
			"If another address has %q or gets the ID %q, also under another provider alias, don't apply this plan. "+
			"It can delete both objects, or leave one object with two addresses, and removing one of those later can delete it. "+
			"Give each address its earlier `id` and `create_token` again. "+
			"Or, if %q can be deleted and the configuration has %q at no other address, take the other address out of the state, and plan again:\n\n"+
			shellCommands("    terraform state rm '<other address>'")+"\n\n"+
			"The section \"Two addresses for one object\" of the guide \"Known limitations\" has the steps that exchange two objects.",
			v.kind, own.id, next.id, key.proves(next.id, live), token, next.id, own.id, own.id, next.id)))
	if v.planTakeover != nil {
		v.planTakeover(ctx, p, live, resp)
	}
	v.warnUnchecked(ctx, req, resp, own)
}

func (v nameView) warnUnsettledReplacement(ctx context.Context, resp *resource.ModifyPlanResponse, own, next plannedID, live createLookup, open bool) {
	advice := ""
	if open {
		advice = " If another resource supplies an unknown value, apply that resource first with " + shellCommands("terraform apply -target='<dependency-address>'") + "."
	}
	if v.settling(live) {
		// The create plan runs again with no prior row. Let it recognize
		// this replacement so it skips removals from the incomplete read.
		resp.Diagnostics.Append(replacementKey.set(ctx, resp.Private, replacementMark{})...)
	}
	resp.Diagnostics.AddAttributeWarning(path.Root("id"), fmt.Sprintf("Could not compare the %s %q with the configuration", v.kind, next.id),
		redactDiagnosticText(fmt.Sprintf("This plan replaces the %s %q by %q, which already exists. The platform reports it as `%s`. "+
			"This plan can't tell whether it fits, because it's still changing or a setting isn't known yet. "+
			"Unless `create_before_destroy` is set, apply refuses the replacement, sends nothing and keeps the row. "+
			"Plan again once %q is ready and every setting is known.%s", v.kind, own.id, next.id, live.state, next.id, advice)))
}

// warnUnchecked leaves out references that this apply creates itself. Every
// rename of a stack has those. The delete waits for their creates, but goes on
// if one hasn't started (see awaitReference).
func (v nameView) warnUnchecked(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own plannedID) {
	var open []string
	id := configuredID(ctx, req.Config, &resp.Diagnostics)
	if id.IsUnknown() {
		open = append(open, fmt.Sprintf("- `id` isn't known until apply. Another %s can already have that name.", v.kind))
	}
	for _, name := range v.references {
		var value attr.Value
		if !req.Config.GetAttribute(ctx, path.Root(name), &value).HasError() && partlyUnknown(value) {
			open = append(open, fmt.Sprintf("- `%s` isn't known until apply. It can name something that doesn't exist.", name))
		}
	}
	// An unfit create is refused before the delete, so nothing is deleted then.
	if len(open) == 0 || v.unfit != nil && !v.unfit(ctx, resp.Plan, req.Config).none() {
		return
	}
	summary, detail := uncheckedReplacement(v.kind, own.id, open, id.IsUnknown() || id.IsNull() || id.ValueString() == own.id)
	resp.Diagnostics.AddWarning(summary, redactDiagnosticText(detail))
}

func (v nameView) warnChangedToken(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own, next plannedID) {
	if !strings.HasPrefix(own.id, "tf-") ||
		!matchesDerivedPlanID(ctx, req.Config, next.target(), v.resourceType, next.id) ||
		matchesDerivedPlanID(ctx, req.Config, own.target(), v.resourceType, own.id) {
		return
	}
	summary, detail := changedReplacementToken(v.kind, own.id)
	resp.Diagnostics.AddWarning(summary, redactDiagnosticText(detail))
}

// replacementOccupant finds the object that has the new name. It also says why
// the delete half would refuse, as far as the plan can tell without comparing.
func (v nameView) replacementOccupant(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, own, next plannedID) (createLookup, createRefusal) {
	if why := v.plannedParentUnmet(ctx, next, own); !why.none() {
		return createLookup{}, why
	}
	needs := v.needsOf(ctx, resp.Plan, req.Config, next)
	if why, err := v.blockedBy(ctx, next, own, needs); err == nil && !why.none() {
		return createLookup{}, why
	}
	live := createLookup{}
	if next.id != "" && next != own {
		if live = v.look(ctx, next); live.failed() {
			return createLookup{}, createRefusal{}
		}
	}
	if !live.found || goingAway(live.state) || live.uid == rowUID(ctx, req, &resp.Diagnostics) {
		if why, err := v.unmetBy(ctx, next, needs); err == nil && !why.none() {
			return createLookup{}, why
		}
		return createLookup{}, createRefusal{}
	}
	return live, createRefusal{}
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
	return v.meta.plannedIDs.creates(v.parentOf(next))
}

func (v nameView) pendingParentOwner(next plannedID) bool {
	p := v.parentCheck
	return p != nil && p.pendingOwner != nil && p.pendingOwner(next.target())
}

// changesParent reports whether the new object needs a parent that the old one
// doesn't prove.
func (v nameView) changesParent(next, own plannedID) bool {
	return v.parentCheck != nil && next.parent != "" && (next.parent != own.parent || next.target() != own.target())
}

func (v nameView) parentOf(next plannedID) plannedID {
	return plannedID{kind: v.parentCheck.resourceType, region: next.region, project: next.project, id: next.parent}
}

func (v nameView) unmetParent(ctx context.Context, next, own plannedID) (createRefusal, error) {
	if !v.changesParent(next, own) {
		return createRefusal{}, nil
	}
	return lacks(next.target(), v.parentCheck.kind, next.parent, v.parentCheck.lookup(ctx, next))
}
