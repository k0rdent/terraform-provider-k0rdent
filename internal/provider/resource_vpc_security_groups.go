package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var (
	_ resource.Resource                 = (*vpcSecurityGroupsResource)(nil)
	_ resource.ResourceWithConfigure    = (*vpcSecurityGroupsResource)(nil)
	_ resource.ResourceWithImportState  = (*vpcSecurityGroupsResource)(nil)
	_ resource.ResourceWithIdentity     = (*vpcSecurityGroupsResource)(nil)
	_ resource.ResourceWithModifyPlan   = (*vpcSecurityGroupsResource)(nil)
	_ resource.ResourceWithUpgradeState = (*vpcSecurityGroupsResource)(nil)
)

func newVPCSecurityGroupsResource() resource.Resource { return &vpcSecurityGroupsResource{} }

type vpcSecurityGroupsResource struct {
	meta *Meta

	// beforeClear is a test seam that runs in Delete between the read and the clear.
	beforeClear func()
}

type vpcSecurityGroupsModel struct {
	VPC            types.String   `tfsdk:"vpc"`
	Region         types.String   `tfsdk:"region"`
	Project        types.String   `tfsdk:"project"`
	SecurityGroups types.List     `tfsdk:"security_groups"`
	Attached       types.List     `tfsdk:"attached"`
	State          types.String   `tfsdk:"state"`
	Timeouts       timeouts.Value `tfsdk:"timeouts"`

	uid string
}

func (r *vpcSecurityGroupsResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(vpcSecurityGroupsResourceSuffix)
}

func (r *vpcSecurityGroupsResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[vpcSecurityGroupsResourceSuffix].upgraders()
}

func (r *vpcSecurityGroupsResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Version: stateHistories[vpcSecurityGroupsResourceSuffix].version(),
		MarkdownDescription: "The security groups attached to a VPC, in the order the fabric applies them.\n\nThe platform " +
			"creates a VPC with its cluster or instance group. Terraform can write only the binding because " +
			"the VPC has no lifecycle of its own. It is a whole-list replace: the groups named here are " +
			"attached, and any attached before and absent now are detached. A list without the VPC's " +
			"default group replaces it, and with it the default's rules for traffic between the VPC's " +
			"subnets. To keep them, list the default group's id too.\n\n**Destroying this resource does not " +
			"leave the VPC unfiltered.** It reinstates the VPC's platform-managed DEFAULT group. From the " +
			"k0rdent API v1.3.0-rc.3, a new VPC's default group permits traffic between the VPC's own " +
			"subnet prefixes and nothing else. Traffic leaving the VPC needs a group of your own. A default " +
			"group from an earlier release also carries an allow-all egress rule, which never took effect " +
			"on the `nico` fabric.\n\nFrom the API v1.3.0-rc.4, a VPC with no subnet prefixes, or more than " +
			"16, has no default group, and its binding starts empty. The platform won't take the groups off " +
			"such a VPC once any are bound. Destroy warns and removes the binding from state. The groups " +
			"remain attached until the platform deletes the VPC with its cluster or instance group. A " +
			"delete of one of those groups in the same run waits for that. The plan warns when a binding is " +
			"created on such a VPC, if the VPC is known by then, and the apply warns again. A plan that " +
			"sends such a VPC an empty list is refused, if the VPC is known by then.\n\nA replacement " +
			"destroys the old binding, so it does either of these to the old VPC. The plan warns about a " +
			"destroy, and about a replacement that a change to `vpc`, `region` or `project` causes. It " +
			"can't warn about one forced by `-replace` or `replace_triggered_by`, because Terraform decides " +
			"those without asking the provider.\n\nA destroy only clears the binding this resource holds. " +
			"Destroy first reads the VPC. It compares the groups and their order with the last read. If the " +
			"list differs or another binding wrote it in this apply, destroy leaves the VPC alone. It warns " +
			"and removes the old binding from state. `create_before_destroy` works on the same VPC because " +
			"the new binding writes first. Destroy leaves that binding in place even when the group list is " +
			"identical, as with `-replace`. It also means a destroy doesn't undo a binding that another " +
			"configuration or the console set since the last refresh. Writes to the same VPC from this " +
			"apply wait for the destroy's read and write to finish. A change from anywhere else that lands " +
			"between them is still overwritten, because the platform has no conditional write for a " +
			"binding.\n\nA cluster or instance group can take the VPC with it during destroy. A later plan " +
			"warns for a binding it would write if the owner is deleting or failed after teardown. If the " +
			"VPC is still gone when the apply runs, the apply fails with an error naming the VPC. Running " +
			"`terraform destroy` finishes the teardown.\n\nThese groups are applied *after* the owning " +
			"cluster or instance group's own groups, so an interface inside this VPC filters on the owner's " +
			"groups first. A group attached to both is applied once, at the owner's position. Writing here " +
			"re-renders the owner's network bundles, which is why the owner goes transitional for a moment.\n" +
			"\nOnly a VPC on the `nico` fabric backend can carry security groups. Read `backend` from the `" +
			ResourceName(vpcDataSourceSuffix) +
			"` data source first. A live VPC always has `state`, so `state == null` marks a held read after " +
			"an interrupted destroy. A precondition on `backend` needs `state == null ||` to let that read " +
			"pass. If another expression can't use the held values, `terraform destroy -refresh=false` " +
			"finishes the teardown.\n\nRequires `region` and `project` on the provider.",
		Blocks: map[string]schema.Block{
			nameTimeouts: timeouts.Block(ctx, timeouts.Opts{
				Create: true, Update: true, Delete: true,
			}),
		},
		Attributes: map[string]schema.Attribute{
			nameRegion:  regionAttribute(),
			nameProject: projectAttribute(),
			"vpc": schema.StringAttribute{
				Required: true,
				MarkdownDescription: "Id of the VPC to bind. This is also the id this resource is " +
					"imported by, because a VPC has exactly one binding.",
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{urlSafeIdentifier},
			},
			nameSecurityGroups: schema.ListAttribute{
				Required:    true,
				ElementType: types.StringType,
				MarkdownDescription: "Ids of the groups to attach, in the order the fabric should " +
					"apply them. Order is significant: it reaches the fabric as written, and rule " +
					"evaluation is first-match.\n\n" +
					"An empty list is accepted and means *reinstate the default group*, not " +
					"*attach nothing*. A VPC with no default group refuses it: the plan fails if the VPC " +
					"is known by then, and the apply fails with `409` otherwise.",
				Validators: []validator.List{
					listvalidator.SizeAtMost(k0rdent.VPCSecurityGroupsRequestSecurityGroupsMaxItems),
					idList("security group id"),
				},
			},
			"attached": schema.ListAttribute{
				Computed:    true,
				ElementType: types.StringType,
				MarkdownDescription: "What the platform reports as attached after the write. This " +
					"differs from `security_groups` when the list sent was empty, because the " +
					"default group is then reported here explicitly.",
				PlanModifiers: []planmodifier.List{attachedGroups{"Planned as `security_groups` when that names any group."}},
			},
			nameState: schema.StringAttribute{
				Computed: true,
				MarkdownDescription: "The VPC's lifecycle state as last read. `updating` means the platform accepted the binding and " +
					"is rendering it onto the owner's network bundles. `attached` shows the target list. The fabric " +
					"may still enforce the previous list.",
			},
		},
	}
	describeReplacement(&resp.Schema, "binding")
}

func (r *vpcSecurityGroupsResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.meta = configureMeta(req.ProviderData, &resp.Diagnostics)
}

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
	if !destroying && r.refuseBindingWrite(ctx, planned, prior, creating, &resp.Diagnostics) {
		return
	}

	if !creating && destroying {
		oldDefault := r.scopedDefaultGroup(ctx, prior.VPC, prior.Region, prior.Project)
		warnBindingDestroy(&resp.Diagnostics, prior.VPC.ValueString(), oldDefault)
		return
	}
	replacing, known := plannedReplacements(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if !known || len(replacing) > 0 {
		oldDefault := r.scopedDefaultGroup(ctx, prior.VPC, prior.Region, prior.Project)
		warnBindingReplacement(&resp.Diagnostics, prior.VPC.ValueString(), oldDefault, replacing)
	}
	planSettledState(ctx, vpcStates.settle, req, resp)
}

func (r *vpcSecurityGroupsResource) refuseBindingWrite(ctx context.Context, planned, prior vpcSecurityGroupsModel,
	creating bool, diags *diag.Diagnostics) bool {
	empty := !planned.SecurityGroups.IsUnknown() && len(planned.SecurityGroups.Elements()) == 0
	emptying := empty && (creating || !planned.SecurityGroups.Equal(prior.SecurityGroups) ||
		!planned.VPC.Equal(prior.VPC))
	if !creating && !emptying {
		return false
	}
	if r.scopedDefaultGroup(ctx, planned.VPC, planned.Region, planned.Project) != defaultGroupMissing {
		return false
	}
	if emptying {
		refuseEmptyBinding(diags, planned.VPC.ValueString())
		return true
	}
	warnNoDefaultOnCreate(diags, planned.VPC.ValueString())
	return false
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

func (r *vpcSecurityGroupsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	r.apply(ctx, req.Plan.Get, timeouts.Value.Create, &resp.State, resp.Private, &resp.Diagnostics,
		vpcSecurityGroupsApplyOptions{created: func(ctx context.Context, state vpcSecurityGroupsModel) {
			resp.Diagnostics.Append(recordUID(ctx, resp.Private, state.uid)...)
			// The plan can't warn about a VPC it didn't know yet.
			if r.scopedDefaultGroup(ctx, state.VPC, state.Region, state.Project) == defaultGroupMissing {
				warnNoDefaultOnCreate(&resp.Diagnostics, state.VPC.ValueString())
			}
		}})
}

func (r *vpcSecurityGroupsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var prior vpcSecurityGroupsModel
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	r.apply(ctx, req.Plan.Get, timeouts.Value.Update, &resp.State, resp.Private, &resp.Diagnostics,
		vpcSecurityGroupsApplyOptions{prior: &prior, held: req.Private})
}

type vpcSecurityGroupsApplyOptions struct {
	prior   *vpcSecurityGroupsModel
	held    privateState
	created func(context.Context, vpcSecurityGroupsModel)
}

func (r *vpcSecurityGroupsResource) apply(ctx context.Context, get func(context.Context, any) diag.Diagnostics,
	limit func(timeouts.Value, context.Context, time.Duration) (time.Duration, diag.Diagnostics),
	dst *tfsdk.State, private privateWriter, diags *diag.Diagnostics, opts vpcSecurityGroupsApplyOptions) {
	const action = "attach the security groups to the VPC"
	var plan vpcSecurityGroupsModel
	ctx, cancel, target, ok := beginScoped(ctx, get, limit, diags, r.meta, vpcStates, &plan)
	if !ok {
		return
	}
	defer cancel()
	if !r.confirmBindingUpdate(ctx, target, opts.prior, opts.held, diags) {
		return
	}

	// Never nil: an omitted securityGroups is a 422, not "change nothing".
	groups := []string{}
	diags.Append(plan.SecurityGroups.ElementsAs(ctx, &groups, false)...)
	if diags.HasError() {
		return
	}

	vpc := plan.VPC.ValueString()
	// Held from the write to its record, so an older instance's destroy sees both or neither.
	release := vpcBindingsOf(r.meta).hold(target, vpc)
	set, busy, waitErr, err := r.sendBinding(ctx, target, vpc, groups, nil)
	token := newBindingToken()
	if set.JSON202 != nil {
		vpcBindingsOf(r.meta).wrote(target, vpc, set.JSON202.SecurityGroups, token)
	}
	release()
	if waitErr != nil {
		busy.report(diags, action, set.HTTPResponse, set.Body, waitErr)
		return
	}
	if set.JSON202 == nil {
		if addMissingVPCError(diags, action, target, set.HTTPResponse, set.Body, vpc, "") {
			return
		}
		addAPIError(diags, action, set.HTTPResponse, set.Body, err)
		if refusal := apiErrorOf(set.HTTPResponse, set.Body); refusal != nil && refusal.HasReason("CONFLICT_IMMUTABLE") {
			diags.AddWarning(
				"Check the VPC's fabric backend",
				fmt.Sprintf("Only a VPC on the `nico` backend can carry security groups; attaching "+
					"is refused on any other. Read `backend` on `%s` for %q before retrying.",
					ResourceName(vpcDataSourceSuffix), vpc),
			)
		}
		return
	}

	// The 202 committed the binding, so state records it before the wait.
	diags.Append(bindingWriteKey.set(ctx, private, token)...)
	diags.Append(dst.SetAttribute(ctx, path.Root("vpc"), vpc)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameRegion), target.region)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameProject), target.project)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameSecurityGroups), plan.SecurityGroups)...)
	if diags.HasError() {
		return
	}

	if err := r.waitForSettled(ctx, target, vpc); err != nil {
		addWaitError(diags, "The VPC did not settle after the security groups were attached", err)
		return
	}

	out, found := r.readBack(ctx, target, plan, diags)
	if !found {
		return
	}
	diags.Append(dst.Set(ctx, &out)...)
	if opts.created != nil {
		opts.created(ctx, out)
	}
}

func (r *vpcSecurityGroupsResource) confirmBindingUpdate(ctx context.Context, target clusterTarget,
	prior *vpcSecurityGroupsModel, held privateState, diags *diag.Diagnostics) bool {
	if prior == nil {
		return true
	}
	o := scopedOps[vpcSecurityGroupsModel, k0rdent.VPC]{states: vpcStates, read: r.read}
	_, ok := o.confirmUpdate(ctx, target, *prior, held, diags)
	return ok
}

func (r *vpcSecurityGroupsResource) readBack(ctx context.Context, target clusterTarget, plan vpcSecurityGroupsModel, diags *diag.Diagnostics) (vpcSecurityGroupsModel, bool) {
	vpc := plan.VPC.ValueString()
	return readSettled(func() (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
		out, found, d, err := settledRead(ctx, plan.State, vpcStates.settle,
			func(ctx context.Context) (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
				return r.read(ctx, target, plan, plan)
			},
			func(m vpcSecurityGroupsModel) types.String { return m.State },
			func(ctx context.Context) error { return r.waitForSettled(ctx, target, vpc) })
		if err != nil {
			addWaitError(&d, "The VPC did not settle after the security groups were attached", err)
		}
		return out, found, d
	}, "The VPC could not be read back",
		fmt.Sprintf("The security groups were attached to %q and reading it afterwards answered 404.", vpc), diags)
}

func (r *vpcSecurityGroupsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	scopedOps[vpcSecurityGroupsModel, k0rdent.VPC]{meta: r.meta, states: vpcStates, read: r.read}.Read(ctx, req, resp)
}

func (m vpcSecurityGroupsModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.VPC.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *vpcSecurityGroupsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	const action = "return the VPC to its default security group"
	var state vpcSecurityGroupsModel
	ctx, cancel, target, ok := beginScoped(ctx, req.State.Get, timeouts.Value.Delete, &resp.Diagnostics, r.meta, vpcStates, &state)
	if !ok {
		return
	}
	defer cancel()
	vpc := state.VPC.ValueString()
	owned := vpcStates.deleteTarget(deleteIdentity{id: vpc, uid: heldUID(ctx, req.Private), binding: true}, vpcReader(r.meta, target, vpc))

	// Held from the read to the write, busy wait included, or a write let in between would be wiped.
	release := vpcBindingsOf(r.meta).hold(target, vpc)
	defer release()

	got, httpResp, raw, err := owned.read(ctx)
	switch {
	case isNotFound(httpResp, raw):
		return
	case got == nil:
		addAPIError(&resp.Diagnostics, "read the VPC before returning it to its default security group", httpResp, raw, err)
		return
	}
	if moved := owned.identity.check(owned.kind, uidOf(got.Uid)); moved != nil {
		addDeleteError(&resp.Diagnostics, "Could not read the VPC before returning it to its default security group", moved)
		return
	}
	live := got.SecurityGroups
	lastRead, diags := lastReadBinding(ctx, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	own := bindingToken(ctx, req.Private)
	verdict := destroyVerdict(live, lastRead, vpcBindingsOf(r.meta).newerThan(target, vpc, own))
	if verdict != bindingOurs {
		// Its own default alone is where a clear would leave it, so there's nothing to warn about.
		if onlyDefault, d := r.allDefaultGroups(ctx, target, live); onlyDefault && !d.HasError() {
			return
		}
	}
	switch verdict {
	case bindingNewer:
		resp.Diagnostics.AddWarning(
			"Left the newer binding on the VPC",
			redactDiagnosticText(fmt.Sprintf("%q holds %s, which a newer instance of this resource wrote earlier in this "+
				"apply. That's how `create_before_destroy` runs a replacement: the new binding is "+
				"written first and the old one is destroyed after. Clearing it would have taken the "+
				"new groups off and put the VPC's DEFAULT group back on, so the old binding was only "+
				"dropped from state.", vpc, groupList(live))),
		)
		return
	case bindingChanged:
		resp.Diagnostics.AddWarning(
			"Left a binding this resource no longer holds",
			redactDiagnosticText(fmt.Sprintf("%q holds %s, and this resource last read %s there. Something else has set it "+
				"since, such as another configuration or the console. Clearing it would have taken "+
				"those groups off and put the VPC's DEFAULT group back on, so the VPC was left as it is "+
				"and this resource was only dropped from state. To put the VPC back on DEFAULT, set "+
				"its groups to [] from whatever manages it now.", vpc, groupList(live), groupList(lastRead))),
		)
		return
	}

	// Checked before the write. The refusal is handled below too, for a read that couldn't tell.
	if defaultGroupOf(ctx, r.meta, target, *got) == defaultGroupMissing {
		r.leaveBound(target, vpc, live, &resp.Diagnostics)
		return
	}

	if r.beforeClear != nil {
		r.beforeClear()
	}
	set, busy, waitErr, err := r.sendBinding(ctx, target, vpc, []string{}, &owned)
	var another anotherObject
	switch {
	case errors.Is(err, errDeleteTargetGone):
		return
	case errors.As(err, &another):
		another.report(&resp.Diagnostics)
		return
	case refusedForNoDefault(set.HTTPResponse, set.Body):
		r.leaveBound(target, vpc, live, &resp.Diagnostics)
		return
	case waitErr != nil:
		busy.report(&resp.Diagnostics, action, set.HTTPResponse, set.Body, waitErr)
		return
	case isNotFound(set.HTTPResponse, set.Body):
		return
	case set.JSON202 == nil:
		addAPIError(&resp.Diagnostics, action, set.HTTPResponse, set.Body, err)
		return
	}

	release()
	if err := r.waitForSettled(ctx, target, vpc); err != nil {
		addWaitError(&resp.Diagnostics, "The VPC did not settle after its groups were detached", err)
	}
}

func (r *vpcSecurityGroupsResource) sendBinding(ctx context.Context, target clusterTarget, vpc string,
	groups []string, owned *deleteTarget[k0rdent.VPC]) (*k0rdent.SetVPCSecurityGroupsResponse, *busyRetry, error, error) {
	busy := newBusyRetry("setVPCSecurityGroups", r.meta.Wait, vpcDependency(r.meta, target, vpc))
	var set *k0rdent.SetVPCSecurityGroupsResponse
	var err error
	write := func(ctx context.Context) (*http.Response, []byte, error) {
		set, err = r.meta.Client.SetVPCSecurityGroupsWithResponse(ctx, target.region, target.project, vpc,
			k0rdent.VPCSecurityGroupsRequest{SecurityGroups: groups})
		return rawWriteResult(set, err)
	}
	waitErr := busy.sendUntilSettled(ctx, func(ctx context.Context) (*http.Response, []byte, error) {
		if owned == nil {
			return write(ctx)
		}
		var resp *http.Response
		var body []byte
		resp, body, err = owned.checkThenSend(ctx, write)
		return resp, body, err
	})
	if set == nil {
		set = &k0rdent.SetVPCSecurityGroupsResponse{}
	}
	return set, busy, waitErr, err
}

func (r *vpcSecurityGroupsResource) leaveBound(target clusterTarget, vpc string, groups []string, diags *diag.Diagnostics) {
	vpcBindingsOf(r.meta).leftOnVPC(target, vpc, groups)
	warnLeftBound(diags, vpc, groups)
}

type bindingVerdict int

const (
	bindingOurs bindingVerdict = iota
	bindingNewer
	bindingChanged
)

// newer goes first: only it tells a replacement that wrote the same groups again from no change.
// Nothing recorded to compare, which only a failed create leaves, counts as this instance's.
func destroyVerdict(live, lastRead, newer []string) bindingVerdict {
	switch {
	case newer != nil && slices.Equal(live, newer):
		return bindingNewer
	case len(lastRead) > 0 && !slices.Equal(live, lastRead):
		return bindingChanged
	default:
		return bindingOurs
	}
}

func lastReadBinding(ctx context.Context, state vpcSecurityGroupsModel) ([]string, diag.Diagnostics) {
	from := state.Attached
	if from.IsNull() || from.IsUnknown() {
		from = state.SecurityGroups
	}
	var out []string
	if from.IsNull() || from.IsUnknown() {
		return out, nil
	}
	diags := from.ElementsAs(ctx, &out, false)
	return out, diags
}

var bindingWriteKey = privateKey[string]{"binding_write", "the binding write"}

func newBindingToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error.
	return hex.EncodeToString(b)
}

func bindingToken(ctx context.Context, private privateState) string {
	token, _ := bindingWriteKey.get(ctx, private)
	return token
}

func (l *bindingLedger) hold(target clusterTarget, vpc string) func() {
	l.mu.Lock()
	if l.held == nil {
		l.held = map[string]*sync.Mutex{}
	}
	key := bindingKey(target, vpc)
	m, ok := l.held[key]
	if !ok {
		m = &sync.Mutex{}
		l.held[key] = m
	}
	l.mu.Unlock()
	m.Lock()
	var once sync.Once
	return func() { once.Do(m.Unlock) }
}

func (l *bindingLedger) wrote(target clusterTarget, vpc string, groups []string, token string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byVPC == nil {
		l.byVPC = map[string]bindingWrite{}
	}
	// Never nil, so a recorded write of nothing still reads as a write.
	l.byVPC[bindingKey(target, vpc)] = bindingWrite{groups: append([]string{}, groups...), token: token}
}

func (l *bindingLedger) newerThan(target clusterTarget, vpc, own string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.byVPC[bindingKey(target, vpc)]
	if !ok || (own != "" && w.token == own) {
		return nil
	}
	return w.groups
}

func (r *vpcSecurityGroupsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	importScoped(ctx, r.meta, importForm{
		resource: ResourceName(vpcSecurityGroupsResourceSuffix),
		key:      "vpc",
	}, req, resp)
}

func (r *vpcSecurityGroupsResource) IdentitySchema(_ context.Context, _ resource.IdentitySchemaRequest, resp *resource.IdentitySchemaResponse) {
	resp.IdentitySchema = scopedIdentitySchema("vpc", "")
}

func (r *vpcSecurityGroupsResource) read(ctx context.Context, target clusterTarget, at, prior vpcSecurityGroupsModel) (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, "VPC", vpcReader(r.meta, target, at.VPC.ValueString()))
	if got == nil {
		return vpcSecurityGroupsModel{}, false, diags
	}

	attached, d := types.ListValueFrom(ctx, types.StringType, got.SecurityGroups)
	diags.Append(d...)

	out := vpcSecurityGroupsModel{
		VPC:      types.StringValue(at.VPC.ValueString()),
		Region:   prior.Region,
		Project:  prior.Project,
		Timeouts: prior.Timeouts,
		Attached: attached,
		State:    types.StringNull(),
	}
	if got.State != nil {
		out.State = types.StringValue(string(*got.State))
	}

	// An empty configured list means the platform's default, and only the VPC's own default group satisfies it.
	switch {
	case prior.SecurityGroups.IsNull() || prior.SecurityGroups.IsUnknown():
		// An import holding only that default records [], the configuration the contract documents for it.
		out.SecurityGroups = attached
		if len(got.SecurityGroups) > 0 {
			defaults, d := r.allDefaultGroups(ctx, target, got.SecurityGroups)
			diags.Append(d...)
			if defaults {
				out.SecurityGroups = types.ListValueMust(types.StringType, []attr.Value{})
			}
		}
	case len(prior.SecurityGroups.Elements()) == 0:
		out.SecurityGroups = prior.SecurityGroups
		defaults, d := r.allDefaultGroups(ctx, target, got.SecurityGroups)
		diags.Append(d...)
		if !defaults {
			out.SecurityGroups = attached
		}
	default:
		out.SecurityGroups = attached
	}

	out.uid = uidOf(got.Uid)
	return out, true, diags
}

func (r *vpcSecurityGroupsResource) allDefaultGroups(ctx context.Context, target clusterTarget, ids []string) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	for _, id := range ids {
		got, err := r.meta.Client.GetSecurityGroupWithResponse(ctx, target.region, target.project, id)
		if err != nil {
			addAPIError(&diags, "read a security group attached to the VPC", nil, nil, err)
			return false, diags
		}
		if isNotFound(got.HTTPResponse, got.Body) {
			return false, diags
		}
		if got.JSON200 == nil {
			addAPIError(&diags, "read a security group attached to the VPC", got.HTTPResponse, got.Body, nil)
			return false, diags
		}
		if got.JSON200.OwnerKind == nil || *got.JSON200.OwnerKind != k0rdent.SecurityGroupOwnerKindVpc {
			return false, diags
		}
	}
	return true, diags
}

func (r *vpcSecurityGroupsResource) waitForSettled(ctx context.Context, target clusterTarget, vpc string) error {
	return vpcStates.awaitSettled(ctx, r.meta.Wait, "the VPC's security group binding to be rendered",
		vpcReader(r.meta, target, vpc))
}

func vpcReader(meta *Meta, target clusterTarget, vpc string) stateRead[k0rdent.VPC] {
	return func(ctx context.Context) (*k0rdent.VPC, *http.Response, []byte, error) {
		return readJSON200(meta.Client.GetVPCWithResponse(ctx, target.region, target.project, vpc))
	}
}

func vpcDependency(meta *Meta, target clusterTarget, vpc string) dependency {
	return dependsOn(fmt.Sprintf("the VPC %q", vpc), vpcReader(meta, target, vpc), vpcStates.state,
		string(k0rdent.VPCStateCreating), string(k0rdent.VPCStateUpdating))
}

var vpcStates = stateKind[k0rdent.VPC]{
	name: "VPC",
	uid:  func(v k0rdent.VPC) string { return uidOf(v.Uid) },
	state: func(v k0rdent.VPC) (string, bool) {
		return stateString(v.State), stateString(v.State) != ""
	},
	detail: func(v k0rdent.VPC) string { return stateDetail(v.StateMessage, "") },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			string(k0rdent.VPCStateActive):   {verdict: settled},
			string(k0rdent.VPCStateCreating): {verdict: keepWaiting},
			string(k0rdent.VPCStateUpdating): {verdict: keepWaiting},
			string(k0rdent.VPCStateDeleting): {verdict: keepWaiting},
			string(k0rdent.VPCStateFailed):   {verdict: failsTerminally, detail: true},
		},
	},
}
