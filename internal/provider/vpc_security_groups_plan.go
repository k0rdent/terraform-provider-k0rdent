package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const defaultGroupFilters = "From the k0rdent API v1.3.0-rc.3, a new VPC's default group " +
	"permits traffic between the VPC's own subnet prefixes and nothing else. So traffic between " +
	"those prefixes is permitted, and all other traffic, in or out, is denied unless the " +
	"cluster or instance group's own groups permit it. A default group from an earlier " +
	"release also carries an allow-all egress rule, which never took effect on the nico fabric."

const ifNoDefaultGroup = " If the VPC turns out to have no default group, as a VPC with no " +
	"subnet prefixes or more than 16 doesn't from the k0rdent API v1.3.0-rc.4, the groups stay " +
	"on it until it's deleted, and the resource is only dropped from state."

func warnNoDefaultOnCreate(diags *diag.Diagnostics, vpc string) {
	diags.AddWarning(
		"This binding can't be taken off the VPC later",
		fmt.Sprintf("%q has no default security group to fall back to. %s Once this binding is "+
			"written, a destroy leaves its groups on %q, warns and drops the resource from state. "+
			"They stay until the VPC is deleted with its cluster or instance group.",
			vpc, noDefaultGroupWhy, vpc),
	)
}

func refuseEmptyBinding(diags *diag.Diagnostics, vpc string) {
	diags.AddAttributeError(path.Root(nameSecurityGroups),
		"This VPC can't take an empty list",
		fmt.Sprintf("%q has no default security group to fall back to. %s An empty `security_groups` "+
			"asks for the default group back, so the platform would refuse this write. List at least one "+
			"security group to attach. Nothing was sent: the plan was refused.\n\n"+
			"%s", vpc, noDefaultGroupWhy, destroyRefreshFalse),
	)
}

func (r *vpcSecurityGroupsResource) scopedDefaultGroup(ctx context.Context, vpc, region, project types.String) defaultGroupState {
	if _, ok := known(vpc); !ok {
		return defaultGroupUnknown
	}
	target, ok := knownTarget(r.meta, region, project)
	if !ok {
		return defaultGroupUnknown
	}
	return vpcDefaultGroup(ctx, r.meta, target, vpc.ValueString())
}

func (r *vpcSecurityGroupsResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	defer r.meta.guardAdoptionPlan(ctx, req, resp)
	modifyScopePlan(ctx, r.meta, req, resp)
	warnHeldVPCWrite(ctx, r.meta, req, resp, localVPC)
	if resp.Diagnostics.HasError() {
		return
	}

	var planned, prior vpcSecurityGroupsModel
	creating, destroying := req.State.Raw.IsNull(), req.Plan.Raw.IsNull()
	if !destroying {
		resp.Diagnostics.Append(resp.Plan.Get(ctx, &planned)...)
	}
	if !creating {
		resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	}
	if resp.Diagnostics.HasError() {
		return
	}
	var defaultGroup bindingPlanDefault
	if !destroying {
		var refused bool
		defaultGroup, refused = r.refuseBindingWrite(ctx, planned, prior, creating, &resp.Diagnostics)
		if refused {
			return
		}
	}

	if !creating && destroying {
		oldDefault := r.scopedDefaultGroup(ctx, prior.VPC, prior.Region, prior.Project)
		warnBindingDestroy(&resp.Diagnostics, prior.VPC.ValueString(), oldDefault)
		return
	}
	if creating {
		r.planVPC(ctx, planned, defaultGroup, req, resp)
	}
	replacing, known := plannedReplacements(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if !known || len(replacing) > 0 {
		oldDefault := r.scopedDefaultGroup(ctx, prior.VPC, prior.Region, prior.Project)
		warnBindingReplacement(&resp.Diagnostics, prior.VPC.ValueString(), oldDefault, replacing)
		r.warnBindingDestination(ctx, planned, prior, defaultGroup, req, resp, known)
	}
	if planPendingRender(ctx, req, resp) {
		return
	}
	planRepair(ctx, req, resp, bindingKind, prior.VPC.ValueString())
	planSettledState(ctx, vpcStates.settle, req, resp)
}

// planPendingRender plans the wait for a binding that an earlier apply wrote and
// didn't see rendered, and reports whether it did. A failed VPC ends that wait.
func planPendingRender(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) bool {
	if pending, _ := bindingRenderKey.get(ctx, req.Private); !pending {
		return false
	}
	state := priorState(ctx, req.State)
	if state == failedState {
		resp.Diagnostics.Append(clearBindingRender(ctx, resp.Private)...)
		return false
	}
	planWaitOn(ctx, req, resp, state)
	return true
}

// planVPC plans the UID of the VPC that a new binding writes to. Terraform then
// stops the apply before anything is sent if another VPC has the name by then.
func (r *vpcSecurityGroupsResource) planVPC(ctx context.Context, planned vpcSecurityGroupsModel, fallback bindingPlanDefault,
	req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	vpc, named := known(planned.VPC)
	target, scoped := knownTarget(r.meta, planned.Region, planned.Project)
	if !named || !scoped || r.meta.Client == nil {
		return
	}
	got, _, _, err := sdkHTTPReader(r.bindingWatch(target, vpc, nil).Reader(false))(ctx)
	if err != nil || got == nil || got.UID == nil {
		return // Apply reads it again, and reports what it can't read.
	}
	if state, _ := got.LifecycleState(); goingAway(state) {
		return
	}
	uid := uidOf(got.UID)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("uid"), uid)...)
	if was, dropped := heldBefore(vpc, uid); dropped {
		resp.Diagnostics.AddAttributeWarning(path.Root("vpc"), fmt.Sprintf("The VPC %q has a new uid", vpc),
			redactDiagnosticText(fmt.Sprintf("This binding was on the VPC with UID %q. The VPC under that name has UID %q now, and holds %s. "+
				"Applying this plan attaches `security_groups` to it, and the groups it holds come off.", was, uid, groupList(got.Groups))))
		return
	}
	if fallback.uid != uid {
		fallback = bindingPlanDefault{}
	}
	p := &plannedCreate{plan: resp.Plan, config: req.Config}
	warnVPCBindingRemovals(ctx, p, vpc, got.Groups, fallback, planned.SecurityGroups, &resp.Diagnostics)
}

type bindingPlanDefault struct {
	uid, id string
	state   defaultGroupState
	vpc     *k0rdent.VPC
}

// bindingDefault reads the same catalog used to refuse an empty binding on a
// VPC with no default. For warning-only reads, skip the catalog if the VPC
// already holds only groups that the replacement keeps.
func (r *vpcSecurityGroupsResource) bindingDefault(ctx context.Context, planned vpcSecurityGroupsModel, keep []string) bindingPlanDefault {
	vpc, named := known(planned.VPC)
	target, scoped := knownTarget(r.meta, planned.Region, planned.Project)
	if !named || !scoped || r.meta == nil || r.meta.Client == nil {
		return bindingPlanDefault{}
	}
	watch := r.bindingWatch(target, vpc, nil)
	observed, _, err := watch.Read(ctx, false)
	if err != nil {
		return bindingPlanDefault{}
	}
	if len(keep) > 0 && len(removedTakeoverEntries(observed.SecurityGroups, keep)) == 0 {
		return bindingPlanDefault{}
	}
	pages := cappedPager(OffsetPageLimit)
	id, err := watch.DefaultGroupID(ctx, pages.size, pages.maxPages)
	return bindingPlanDefault{uid: uidOf(watch.UID()), id: id, state: defaultGroupStatus(id != "", err), vpc: observed}
}

func (r *vpcSecurityGroupsResource) refuseBindingWrite(ctx context.Context, planned, prior vpcSecurityGroupsModel,
	creating bool, diags *diag.Diagnostics) (bindingPlanDefault, bool) {
	empty := !planned.SecurityGroups.IsUnknown() && len(planned.SecurityGroups.Elements()) == 0
	emptying := empty && (creating || !planned.SecurityGroups.Equal(prior.SecurityGroups) ||
		!planned.VPC.Equal(prior.VPC))
	if !creating && !emptying {
		return bindingPlanDefault{}, false
	}
	fallback := r.bindingDefault(ctx, planned, nil)
	if fallback.state != defaultGroupMissing {
		return fallback, false
	}
	if emptying {
		refuseEmptyBinding(diags, planned.VPC.ValueString())
		return fallback, true
	}
	warnNoDefaultOnCreate(diags, planned.VPC.ValueString())
	return fallback, false
}

func (r *vpcSecurityGroupsResource) warnBindingDestination(ctx context.Context, planned, prior vpcSecurityGroupsModel,
	fallback bindingPlanDefault, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse, replacing bool) {
	p := &plannedCreate{plan: resp.Plan, config: req.Config, first: true}
	if !replacing || (planned.VPC.Equal(prior.VPC) && planned.Region.Equal(prior.Region) && planned.Project.Equal(prior.Project)) ||
		!explicitTakeoverValue(ctx, p, path.Root(nameSecurityGroups)) {
		return
	}
	// An empty list already read the destination and catalog to check whether
	// apply can restore the default. A nonempty list hasn't read them yet.
	if len(planned.SecurityGroups.Elements()) > 0 {
		sent, ds := optionalStringList(ctx, planned.SecurityGroups)
		if ds.HasError() {
			return
		}
		fallback = r.bindingDefault(ctx, planned, derefOrNil(sent))
	}
	got := fallback.vpc
	if got != nil && got.Uid != nil && !goingAway(stateString(got.State)) {
		warnVPCBindingRemovals(ctx, p, got.Id, got.SecurityGroups, fallback, planned.SecurityGroups, &resp.Diagnostics)
	}
}

func warnVPCBindingRemovals(ctx context.Context, p *plannedCreate, vpc string, have []string, fallback bindingPlanDefault,
	planned types.List, diags *diag.Diagnostics) {
	at := path.Root(nameSecurityGroups)
	if !explicitTakeoverValue(ctx, p, at) {
		return
	}
	sent, ds := optionalStringList(ctx, planned)
	if ds.HasError() {
		return
	}
	want := derefOrNil(sent)
	if len(want) == 0 && fallback.state == defaultGroupPresent {
		want = []string{fallback.id}
	}
	removed := removedTakeoverEntries(have, want)
	if len(removed) == 0 || (len(removed) == 1 && removed[0] == fallback.id) {
		return
	}
	detail := fmt.Sprintf("If this plan lists a create for `%s` on VPC %q, apply takes over the binding.",
		ResourceName(vpcSecurityGroupsResourceSuffix), vpc)
	if p.first {
		detail = fmt.Sprintf("When apply creates the replacement `%s` on VPC %q, it takes over the binding.",
			ResourceName(vpcSecurityGroupsResourceSuffix), vpc)
	}
	switch {
	case fallback.state != defaultGroupUnknown:
		detail += fmt.Sprintf(" It removes %s. Add those groups to the configuration to keep them.", quoteEach(removed))
	case len(want) == 0:
		detail += fmt.Sprintf(" The VPC holds %s. If it has a default group, apply keeps it and removes the other groups. "+
			"This plan couldn't tell which group is the platform's default. If there isn't one, apply refuses the empty list.", quoteEach(removed))
	default:
		detail += fmt.Sprintf(" It removes %s. This plan couldn't tell which group is the platform's default.", quoteEach(removed))
	}
	diags.AddAttributeWarning(at, takeoverRemovalSummary+nameSecurityGroups, redactDiagnosticText(detail))
}

func bindingDefaultCaveat(oldDefault defaultGroupState) string {
	if oldDefault == defaultGroupUnknown {
		return ifNoDefaultGroup
	}
	return ""
}

func warnBindingDestroy(diags *diag.Diagnostics, vpc string, oldDefault defaultGroupState) {
	if oldDefault == defaultGroupMissing {
		diags.AddWarning(
			"Destroying this resource leaves the groups on the VPC",
			fmt.Sprintf("%q has no default security group to fall back to. %s So the destroy "+
				"leaves the tenant security groups on %q, warns and drops this resource from "+
				"state. They keep filtering the VPC until it's deleted with its cluster or "+
				"instance group.", vpc, noDefaultGroupWhy, vpc),
		)
		return
	}
	unsure := bindingDefaultCaveat(oldDefault)
	diags.AddWarning(
		"Destroying this resource changes the VPC's filter",
		fmt.Sprintf("The tenant security groups come off %q and the VPC's platform-managed "+
			"DEFAULT group goes back on. "+defaultGroupFilters+" If the VPC holds anything "+
			"but what this resource last read by the time the destroy runs, it's left as it "+
			"is and the resource is only dropped from state."+unsure,
			vpc),
	)
}

func warnBindingReplacement(diags *diag.Diagnostics, vpc string, oldDefault defaultGroupState, replacing []plannedReplacement) {
	changed := "a change that can't be made in place"
	if len(replacing) > 0 {
		changed = "`" + replacing[0].path.String() + "` changing"
	}
	if oldDefault == defaultGroupMissing {
		diags.AddWarning(
			"Replacing this resource leaves the old groups on the VPC",
			fmt.Sprintf("This plan replaces the binding on %q, because of %s. Terraform destroys "+
				"the old binding as part of that, and %q has no default security group to fall "+
				"back to. %s So its tenant security groups stay on it until it's deleted with "+
				"its cluster or instance group, unless the new binding names the same VPC and "+
				"replaces them.", vpc, changed, vpc, noDefaultGroupWhy),
		)
	} else {
		unsure := bindingDefaultCaveat(oldDefault)
		diags.AddWarning(
			"Replacing this resource changes the VPC's filter",
			fmt.Sprintf("This plan replaces the binding on %q, because of %s. Terraform destroys "+
				"the old binding as part of that, which takes the tenant security groups off %q and "+
				"puts its platform-managed DEFAULT group back on. "+defaultGroupFilters+
				" If the new binding names another VPC, %q stays on DEFAULT after the apply. If "+
				"it names the same VPC, it's on DEFAULT between the destroy and the create. With "+
				"`create_before_destroy` it "+
				"isn't, because the new binding is written first and the destroy that runs after "+
				"finds it and leaves it."+unsure, vpc, changed,
				vpc, vpc),
		)
	}
}
