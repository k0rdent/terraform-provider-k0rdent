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
	// ID is "" for a create that has no name.
	ID string `json:"id,omitempty"`
	// Needs is what else on the platform the create needs, as needs gives it.
	Needs string `json:"needs,omitempty"`
	// UID, Token and Failed describe the object that the plan found under the
	// name. Token is the digest of its create token.
	UID    string `json:"uid,omitempty"`
	Token  string `json:"token,omitempty"`
	Failed bool   `json:"failed,omitempty"`
	// Settings is the digest of what the plan compared, and Users is set if the
	// SSH users are part of it.
	Settings string `json:"settings,omitempty"`
	Users    bool   `json:"users,omitempty"`
	// Refused is why the create doesn't take that object over.
	Refused createRefusal `json:"refused"`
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
	// needs is what the plan of a create names beside its own ID: the remote VPC
	// of a peering, the pool and size of a subnet. It's nil for the other kinds.
	needs func(ctx context.Context, plan tfsdk.Plan) string
	// blocked finds an object under another name that is in the way, for a kind
	// that has such. own is the object that the replacement deletes.
	blocked func(ctx context.Context, next, own plannedID, needs string) (createRefusal, error)
	// unmet says why the platform wouldn't make the object, whatever its name.
	unmet func(ctx context.Context, next plannedID, needs string) (createRefusal, error)
	// takeover says why the object under a name can't be taken over although
	// it's ours. It's false if it couldn't compare everything.
	takeover func(ctx context.Context, p *plannedCreate, at plannedID, live createLookup) (why diag.Diagnostics, compared bool)
	// settings is the digest of what takeover compared, as the object has it now.
	settings func(ctx context.Context, at plannedID, live createLookup, users bool) (string, error)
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
	// A refused replacement leaves its mark in state. A plain delete must not see it.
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
	var mark replacementMark
	switch {
	case known:
		mark = replacementMark{Region: next.region, Project: next.project, Parent: next.parent, ID: next.id,
			Needs: v.needsOf(ctx, resp.Plan)}
		if seen.live.found {
			v.judge(ctx, &mark, req, resp, seen)
		}
	case unnamedCreate(ctx, req.Config, &resp.Diagnostics):
		mark.Refused = unnamedRefusal()
	default:
		return // Nobody can look under a name that only the apply knows.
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
		if !compared {
			return
		}
		if mark.Refused = why; !why.none() {
			resp.Diagnostics.AddAttributeWarning(path.Root("id"), why.Summary,
				redactDiagnosticText("Apply refuses this create and sends nothing.\n\n"+why.Detail))
		}
		digest, err := v.settings(ctx, mark.at(v.resourceType), live, p.users)
		if err != nil {
			return
		}
		mark.Settings, mark.Users = digest, p.users
	}
	mark.UID, mark.Token, mark.Failed = live.uid, tokenDigest(live.token), live.state == failedState
}

// differs says why the create can't take over the object under its name. It's
// false if it couldn't compare them.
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

func unnamedRefusal() createRefusal {
	return createRefusal{unnamedCreateSummary, unnamedCreateReason + " " + unnamedCreateFix}
}

// unnamedCreate reports a configuration with neither `id` nor `create_token`.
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

// refusal says why a create doesn't take over what it finds, if it doesn't.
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
	if had && unnamedCreate(ctx, req.Config, &resp.Diagnostics) {
		v.warn(own, unnamedRefusal(), &resp.Diagnostics)
		return
	}
	next, known := v.renamed(ctx, req, resp)
	if !had || !known {
		return
	}
	needs := v.needsOf(ctx, resp.Plan)
	if why, err := v.blockedBy(ctx, next, own, needs); err == nil && !why.none() {
		v.warn(own, why, &resp.Diagnostics)
		return
	}
	live := createLookup{}
	if next != own {
		if live = v.look(ctx, next); live.failed() {
			return
		}
	}
	if !live.found || goingAway(live.state) || live.uid == rowUID(ctx, req, &resp.Diagnostics) {
		if why, err := v.unmetBy(ctx, next, needs); err == nil && !why.none() {
			v.warn(own, why, &resp.Diagnostics)
		}
		return
	}
	derived := matchesDerivedPlanID(ctx, req.Config, next.target(), v.resourceType, next.id)
	key, decided := plannedKey(ctx, req.Config, next.id, derived, v.tagged, &resp.Diagnostics)
	why := v.refusal(seenCreate{key: key, undecided: !decided, live: live, importID: v.importID(next)}, keepsFailed(ctx, resp.Plan))
	compared := true
	if why.none() {
		why, compared = v.differs(ctx, &plannedCreate{plan: resp.Plan, config: req.Config, first: true}, next, live)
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
	resp.Diagnostics.AddAttributeWarning(path.Root("id"), fmt.Sprintf("The %s %q already exists and is taken over", v.kind, next.id),
		redactDiagnosticText(fmt.Sprintf("This plan replaces the %s %q. Apply deletes that one first, unless `create_before_destroy` is set. "+
			"It then takes over %q instead of creating one, because %s.", v.kind, own.id, next.id, key.proves(next.id, live))))
}

func (v nameView) needsOf(ctx context.Context, plan tfsdk.Plan) string {
	if v.needs == nil {
		return ""
	}
	return v.needs(ctx, plan)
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
	switch {
	case platforms && (next == own || mark.ID == ""):
		// The tenant can neither delete it nor create it again.
		summary, detail := platformOwned(v.kind, createLookup{owner: owner, ownedBy: v.ownedBy}, own.id, v.importID(own))
		v.refuse(own, createRefusal{summary, detail}, ds)
		return true
	case mark.ID == "":
		v.refuse(own, mark.Refused, ds)
		return true
	}
	why, err := v.inTheWay(ctx, mark, own, rowUIDOf(ctx, req))
	switch {
	case err != nil:
		addAdvisedError(ds, fmt.Sprintf("Could not check whether the %s can be replaced", v.kind), fmt.Sprintf(
			"This replacement checks what the create of %q needs before it deletes the %s %q. Nothing was sent, and the row stays in state.", next.id, v.kind, own.id), err)
	case !why.none():
		v.refuse(own, why, ds)
	}
	return err != nil || !why.none()
}

// inTheWay is why the create half would be refused, as the platform is now.
func (v nameView) inTheWay(ctx context.Context, mark replacementMark, own plannedID, held string) (createRefusal, error) {
	next := mark.at(v.resourceType)
	why, err := v.blockedBy(ctx, next, own, mark.Needs)
	takesOver := false
	if err == nil && why.none() && next != own {
		takesOver, why, err = v.occupied(ctx, mark, held)
	}
	if err != nil || !why.none() || takesOver {
		return why, err
	}
	return v.unmetBy(ctx, next, mark.Needs)
}

// occupied looks under the new name again, right before the delete. held is the
// UID of the row's object, which the platform can show there too: a project's
// region isn't part of its name. there is false if the create has to make the
// object, also when the plan found one.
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
	return true, createRefusal{}, nil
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
