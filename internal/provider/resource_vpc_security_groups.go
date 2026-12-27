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

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/listvalidator"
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
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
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
	dst *tfsdk.State, private interface {
		privateState
		privateWriter
	}, diags *diag.Diagnostics, opts vpcSecurityGroupsApplyOptions) {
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
	held := heldUID(ctx, opts.held)
	if held == "" {
		held = heldUID(ctx, private)
	}
	watch := r.bindingWatchForWrite(ctx, target, vpc, held, opts.created == nil, diags)
	if watch == nil {
		return
	}
	sent, token := r.submitBinding(ctx, target, vpc, groups, watch)
	if !checkBindingWrite(diags, action, target, vpc, sent, uidOf(watch.UID())) {
		return
	}

	// The 202 committed the binding, so state records it before the wait.
	diags.Append(recordUID(ctx, private, uidOf(watch.UID()))...)
	diags.Append(bindingWriteKey.set(ctx, private, token)...)
	if opts.created != nil && !watch.HasUID() {
		defer func() { diags.Append(recordUID(ctx, private, uidOf(watch.UID()))...) }()
	}
	setPendingBinding(ctx, dst, plan, target, sent.groups, diags)
	if diags.HasError() {
		return
	}

	if err := r.waitForBinding(ctx, watch); err != nil {
		addWaitError(diags, "The VPC did not settle after the security groups were attached", err)
		return
	}

	r.finishBindingApply(ctx, target, plan, dst, watch, opts.created, diags)
}

func (r *vpcSecurityGroupsResource) submitBinding(ctx context.Context, target clusterTarget, vpc string,
	groups []string, watch *vpcapi.BindingWatch) (bindingSubmission, string) {
	var verify func(context.Context) error
	if watch.HasUID() {
		identity := deleteIdentity{id: vpc, uid: uidOf(watch.UID())}
		verify = vpcStates.deleteTarget(identity, r.bindingReader(target, vpc)).verify
	}
	// Held from the write to its record, so an older instance's destroy sees both or neither.
	ledger := vpcBindingsOf(r.meta)
	release := ledger.hold(target, vpc)
	defer release()
	sent := r.sendBinding(ctx, target, vpc, groups, watch, verify)
	return sent, sent.remember(ledger, target, vpc)
}

func checkBindingWrite(diags *diag.Diagnostics, action apiCall, target clusterTarget, vpc string,
	sent bindingSubmission, expectedUID string) bool {
	err := sent.answer.err
	if sent.accepted && (sent.receiptUID != nil || sent.groups != nil) {
		err = (deleteIdentity{id: vpc, uid: expectedUID}).check("VPC", uidOf(sent.receiptUID))
	}
	var changed anotherObject
	if errors.As(err, &changed) || errors.Is(err, errDeleteTargetGone) {
		addAdvisedError(diags, "Could not confirm the VPC for the binding update",
			"The binding state still holds the original VPC. Run a fresh plan to reconcile it.", err)
		return false
	}
	return sent.admitted(diags, action, func(answer sdkHTTPAnswer) {
		reportBindingWriteRefusal(diags, action, target, vpc, answer)
	})
}

func setPendingBinding(ctx context.Context, dst *tfsdk.State, plan vpcSecurityGroupsModel, target clusterTarget,
	groups []string, diags *diag.Diagnostics) {
	diags.Append(dst.SetAttribute(ctx, path.Root("vpc"), plan.VPC.ValueString())...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameRegion), target.region)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameProject), target.project)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameSecurityGroups), plan.SecurityGroups)...)
	if groups != nil {
		accepted, d := types.ListValueFrom(ctx, types.StringType, groups)
		diags.Append(d...)
		diags.Append(dst.SetAttribute(ctx, path.Root("attached"), accepted)...)
	}
}

func (r *vpcSecurityGroupsResource) finishBindingApply(ctx context.Context, target clusterTarget, plan vpcSecurityGroupsModel,
	dst *tfsdk.State, watch *vpcapi.BindingWatch, created func(context.Context, vpcSecurityGroupsModel), diags *diag.Diagnostics) {
	vpc := plan.VPC.ValueString()
	out, found := r.readBack(ctx, plan, r.bindingWatch(target, vpc, nil), diags)
	if !found {
		return
	}
	acceptedUID := uidOf(watch.UID())
	if moved := (deleteIdentity{id: vpc, uid: acceptedUID, binding: true}).check("VPC", out.uid); moved != nil {
		diags.AddError("The VPC changed while its security groups were being attached",
			redactDiagnosticText(moved.Error()+". The accepted VPC's uid remains in private state, and the "+
				"read-back did not replace the partial state."))
		return
	}
	diags.Append(dst.Set(ctx, &out)...)
	if created != nil {
		created(ctx, out)
	}
}

func (r *vpcSecurityGroupsResource) confirmBindingUpdate(ctx context.Context, target clusterTarget,
	prior *vpcSecurityGroupsModel, held privateState, diags *diag.Diagnostics) bool {
	if prior == nil {
		return true
	}
	o := scopedOps[vpcSecurityGroupsModel, vpcapi.BindingObservation]{states: vpcStates, read: r.read}
	_, ok := o.confirmUpdate(ctx, target, *prior, held, diags)
	return ok
}

func reportBindingWriteRefusal(diags *diag.Diagnostics, what apiCall, target clusterTarget, vpc string, answer sdkHTTPAnswer) {
	if addMissingVPCError(diags, what, target, answer.response, answer.body, vpc, "") {
		return
	}
	addAPIError(diags, what, answer.response, answer.body, answer.err)
	if refusal := apiErrorOf(answer.response, answer.body); refusal != nil && refusal.HasReason("CONFLICT_IMMUTABLE") {
		diags.AddWarning(
			"Check the VPC's fabric backend",
			fmt.Sprintf("Only a VPC on the `nico` backend can carry security groups; attaching "+
				"is refused on any other. Read `backend` on `%s` for %q before retrying.",
				ResourceName(vpcDataSourceSuffix), vpc),
		)
	}
}

func (r *vpcSecurityGroupsResource) bindingWatchForWrite(ctx context.Context, target clusterTarget, vpc string,
	held string, updating bool, diags *diag.Diagnostics) *vpcapi.BindingWatch {
	if !updating || held == "" {
		return r.bindingWatch(target, vpc, nil)
	}
	expected, err := uuid.Parse(held)
	if err != nil {
		diags.AddError("Could not confirm the VPC's UID", "The UID recorded in state is invalid. Run a fresh plan to confirm the VPC's identity.")
		return nil
	}
	watch := r.bindingWatch(target, vpc, &expected)
	if err := watch.Confirm(ctx); err != nil {
		addTypedAPIError(diags, "confirm the VPC before changing its security groups", err)
		return nil
	}
	return watch
}

func (r *vpcSecurityGroupsResource) readBack(ctx context.Context, plan vpcSecurityGroupsModel, watch *vpcapi.BindingWatch, diags *diag.Diagnostics) (vpcSecurityGroupsModel, bool) {
	vpc := plan.VPC.ValueString()
	return readSettled(func() (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
		out, found, d, err := settledRead(ctx, plan.State, vpcStates.settle,
			func(ctx context.Context) (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
				return readVPCBinding(ctx, plan, plan, watch)
			},
			func(m vpcSecurityGroupsModel) types.String { return m.State },
			func(ctx context.Context) error { return r.waitForBinding(ctx, watch) })
		if err != nil {
			addWaitError(&d, "The VPC did not settle after the security groups were attached", err)
		}
		return out, found, d
	}, "The VPC could not be read back",
		fmt.Sprintf("The security groups were attached to %q and reading it afterwards answered 404.", vpc), diags)
}

func (r *vpcSecurityGroupsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	scopedOps[vpcSecurityGroupsModel, vpcapi.BindingObservation]{meta: r.meta, states: vpcStates, read: r.read}.Read(ctx, req, resp)
}

func (m vpcSecurityGroupsModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.VPC.ValueString(), m.uid, m.State, m.Timeouts}
}

func (r *vpcSecurityGroupsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state vpcSecurityGroupsModel
	ctx, cancel, target, ok := beginScoped(ctx, req.State.Get, timeouts.Value.Delete, &resp.Diagnostics, r.meta, vpcStates, &state)
	if !ok {
		return
	}
	defer cancel()
	vpc := state.VPC.ValueString()
	identity := deleteIdentity{id: vpc, uid: heldUID(ctx, req.Private), binding: true}

	// Held from the read to the write, busy wait included, or a write let in between would be wiped.
	release := vpcBindingsOf(r.meta).hold(target, vpc)
	defer release()

	watch := r.bindingWatch(target, vpc, nil)
	got, httpResp, raw, err := sdkHTTPReader(watch.Reader(true))(ctx)
	switch {
	case isNotFound(httpResp, raw):
		return
	case got == nil:
		addAPIError(&resp.Diagnostics, "read the VPC before returning it to its default security group", httpResp, raw, err)
		return
	}
	if moved := identity.check(vpcStates.name, uidOf(got.UID)); moved != nil {
		addDeleteError(&resp.Diagnostics, "Could not read the VPC before returning it to its default security group", moved)
		return
	}
	live := got.Groups
	lastRead, diags := lastReadBinding(ctx, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	own := bindingToken(ctx, req.Private)
	newer, replaced := vpcBindingsOf(r.meta).newerWrite(target, vpc, own)
	verdict := destroyVerdict(live, lastRead, newer.groups)
	if replaced && newer.groups == nil {
		verdict = bindingNewerUnobserved
	}
	if verdict != bindingOurs {
		// Its own default alone is where a clear would leave it, so there's nothing to warn about.
		if onlyDefault, err := watch.UsesDefaultBinding(ctx, *got); onlyDefault && err == nil {
			return
		}
	}
	switch verdict {
	case bindingNewerUnobserved:
		resp.Diagnostics.AddWarning(
			"Left the VPC binding after a newer write",
			redactDiagnosticText(fmt.Sprintf("The platform accepted a newer binding on %q earlier in this apply "+
				"and returned a binding receipt it could not confirm. This destroy left the live binding in place.", vpc)),
		)
		return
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
		warnChangedBinding(&resp.Diagnostics, vpc, live, lastRead)
		return
	}

	if identity.uid == "" {
		identity.uid = uidOf(got.UID)
	}
	owned := vpcStates.deleteTarget(identity, r.bindingReader(target, vpc))
	owned.same = sameBinding(lastRead)
	if r.restoreDefaultBinding(ctx, target, vpc, live, watch, owned.verify, &resp.Diagnostics) {
		release()
		if err := r.waitForBinding(ctx, watch); err != nil {
			addWaitError(&resp.Diagnostics, "The VPC did not settle after its groups were detached", err)
		}
	}
}

func (r *vpcSecurityGroupsResource) restoreDefaultBinding(ctx context.Context, target clusterTarget, vpc string,
	live []string, watch *vpcapi.BindingWatch, verify func(context.Context) error, diags *diag.Diagnostics) bool {
	const action = "return the VPC to its default security group"
	// Checked before the write. The refusal is handled below too, for a read that couldn't tell.
	pages := cappedPager(OffsetPageLimit)
	if defaultGroupStatus(watch.HasDefaultGroup(ctx, pages.size, pages.maxPages)) == defaultGroupMissing {
		r.leaveBound(target, vpc, live, diags)
		return false
	}

	if r.beforeClear != nil {
		r.beforeClear()
	}
	sent := r.sendBinding(ctx, target, vpc, nil, watch, verify)
	switch {
	case errors.Is(sent.answer.err, errDeleteTargetGone):
		return false
	case reportBindingWriteError(diags, sent.answer.err, vpc):
		return false
	case refusedForNoDefault(sent.answer.response, sent.answer.body):
		r.leaveBound(target, vpc, live, diags)
		return false
	}
	return sent.admitted(diags, action, func(answer sdkHTTPAnswer) {
		if !isNotFound(answer.response, answer.body) {
			addAPIError(diags, action, answer.response, answer.body, answer.err)
		}
	})
}

type vpcBindingScope struct{ Client *vpcapi.BindingWatch }

type bindingSubmission struct {
	answer          sdkHTTPAnswer
	busy            *busyRetry
	waitErr         error
	accepted        bool
	groups          []string
	receiptConflict error
	receiptUID      *uuid.UUID
}

func (s bindingSubmission) remember(ledger *bindingLedger, target clusterTarget, vpc string) string {
	if !s.accepted {
		return ""
	}
	// A conflicting receipt still records acceptance so a later destroy leaves the binding in place.
	token := newBindingToken()
	ledger.wrote(target, vpc, s.groups, token)
	return token
}

func (s bindingSubmission) admitted(diags *diag.Diagnostics, action apiCall, refuse func(sdkHTTPAnswer)) bool {
	switch {
	case s.waitErr != nil:
		s.busy.report(diags, action, s.answer.response, s.answer.body, s.waitErr)
	case !s.accepted:
		refuse(s.answer)
	case s.receiptConflict != nil:
		addAPIError(diags, action, nil, nil, s.receiptConflict)
	default:
		return true
	}
	return false
}

func (r *vpcSecurityGroupsResource) sendBinding(ctx context.Context, target clusterTarget, vpc string,
	groups []string, watch *vpcapi.BindingWatch, verify func(context.Context) error) bindingSubmission {
	scope := vpcBindingScope{Client: watch}
	dep := vpcRenderDependency(vpc, watch.LifecycleReader(watch.HasUID()))
	if verify != nil {
		dep = vpcDependency(r.meta, target, vpc)
	}
	busy := newBusyRetry("setVPCSecurityGroups", r.meta.Wait, dep)
	write, answer, waitErr := sendSDKUntilSettled(ctx, busy, func(ctx context.Context) (vpcapi.BindingWrite, behavior.Response, error) {
		if verify != nil {
			if err := verify(ctx); err != nil {
				return vpcapi.BindingWrite{}, behavior.Response{}, err
			}
			ctx = confirmBeforeResend(ctx, verify)
		} else if watch.HasUID() {
			ctx = confirmBeforeResend(ctx, watch.Confirm)
		}
		return scope.Client.SetVPCSecurityGroups(ctx, groups)
	})
	return bindingSubmission{
		answer: answer, busy: busy, waitErr: waitErr,
		accepted: write.Accepted, groups: write.Groups(), receiptConflict: write.ReceiptConflict, receiptUID: write.ReceiptUID,
	}
}

func (r *vpcSecurityGroupsResource) leaveBound(target clusterTarget, vpc string, groups []string, diags *diag.Diagnostics) {
	vpcBindingsOf(r.meta).leftOnVPC(target, vpc, groups)
	warnLeftBound(diags, vpc, groups)
}

type bindingVerdict int

const (
	bindingOurs bindingVerdict = iota
	bindingNewer
	bindingNewerUnobserved
	bindingChanged
)

// A matching newer write wins, even if it set the same groups.
// Without a binding to compare, a failed create still counts as this binding's owner.
func destroyVerdict(live, lastRead, newer []string) bindingVerdict {
	switch {
	case newer != nil && slices.Equal(live, newer):
		return bindingNewer
	case lastRead != nil && !slices.Equal(live, lastRead):
		return bindingChanged
	default:
		return bindingOurs
	}
}

func sameBinding(lastRead []string) func(vpcapi.BindingObservation) error {
	if lastRead == nil {
		return nil
	}
	return func(current vpcapi.BindingObservation) error {
		if !slices.Equal(current.Groups, lastRead) {
			return changedBindingError{live: current.Groups, held: lastRead}
		}
		return nil
	}
}

func reportBindingWriteError(diags *diag.Diagnostics, err error, vpc string) bool {
	var another anotherObject
	if errors.As(err, &another) {
		another.report(diags)
		return true
	}
	var changed changedBindingError
	if errors.As(err, &changed) {
		warnChangedBinding(diags, vpc, changed.live, changed.held)
		return true
	}
	return false
}

type changedBindingError struct {
	live, held []string
}

func (e changedBindingError) Error() string {
	return fmt.Sprintf("the VPC holds %s, not the binding %s this resource last read", groupList(e.live), groupList(e.held))
}

func warnChangedBinding(diags *diag.Diagnostics, vpc string, live, lastRead []string) {
	diags.AddWarning(
		"Left a binding this resource no longer holds",
		redactDiagnosticText(fmt.Sprintf("%q holds %s, and this resource last read %s there. Something else has set it "+
			"since, such as another configuration or the console. Clearing it would have taken "+
			"those groups off and put the VPC's DEFAULT group back on, so the VPC was left as it is "+
			"and this resource was only dropped from state. To put the VPC back on DEFAULT, set "+
			"its groups to [] from whatever manages it now.", vpc, groupList(live), groupList(lastRead))),
	)
}

func lastReadBinding(ctx context.Context, state vpcSecurityGroupsModel) ([]string, diag.Diagnostics) {
	from := state.Attached
	if from.IsNull() || from.IsUnknown() {
		from = state.SecurityGroups
		// An empty configuration requests the default group. It records no observation.
		if len(from.Elements()) == 0 {
			return nil, nil
		}
	}
	if from.IsNull() || from.IsUnknown() {
		return nil, nil
	}
	out := []string{}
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
	// A nil group list records an accepted write whose receipt couldn't be confirmed.
	// An empty array records a readable binding with no groups.
	l.byVPC[bindingKey(target, vpc)] = bindingWrite{groups: slices.Clone(groups), token: token}
}

func (l *bindingLedger) newerThan(target clusterTarget, vpc, own string) []string {
	w, _ := l.newerWrite(target, vpc, own)
	return w.groups
}

func (l *bindingLedger) newerWrite(target clusterTarget, vpc, own string) (bindingWrite, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.byVPC[bindingKey(target, vpc)]
	if !ok || (own != "" && w.token == own) {
		return bindingWrite{}, false
	}
	return w, true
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
	return readVPCBinding(ctx, at, prior, r.bindingWatch(target, at.VPC.ValueString(), nil))
}

func readVPCBinding(ctx context.Context, at, prior vpcSecurityGroupsModel, watch *vpcapi.BindingWatch) (vpcSecurityGroupsModel, bool, diag.Diagnostics) {
	mode := vpcapi.BindingExplicit
	switch {
	case prior.SecurityGroups.IsNull() || prior.SecurityGroups.IsUnknown():
		// Importing the VPC's own default group records an empty configured list.
		mode = vpcapi.BindingInfer
	case len(prior.SecurityGroups.Elements()) == 0:
		mode = vpcapi.BindingDefault
	}
	binding, diags := readObject(ctx, "VPC", sdkHTTPReader(watch.SnapshotReader(mode)))
	if binding == nil {
		return vpcSecurityGroupsModel{}, false, diags
	}
	out := prior
	out.VPC = types.StringValue(at.VPC.ValueString())
	var d diag.Diagnostics
	out.Attached, d = types.ListValueFrom(ctx, types.StringType, binding.Attached)
	diags.Append(d...)
	out.SecurityGroups, d = types.ListValueFrom(ctx, types.StringType, binding.Configured)
	diags.Append(d...)
	out.State = enumOrNull(binding.State)
	out.uid = uidOf(binding.UID)
	if err := binding.DefaultLookupError; err != nil {
		_, _, cause := sdkHTTPResult(behavior.Response{}, err)
		addWaitError(&diags, "Could not read a security group attached to the VPC", cause)
	}
	return out, true, diags
}

func (r *vpcSecurityGroupsResource) waitForSettled(ctx context.Context, target clusterTarget, vpc string) error {
	return r.waitForBinding(ctx, r.bindingWatch(target, vpc, nil))
}

func (r *vpcSecurityGroupsResource) bindingWatch(target clusterTarget, vpc string, uid *uuid.UUID) *vpcapi.BindingWatch {
	return r.meta.vpcScope().Client.WatchBinding(target.region, target.project, vpc, uid)
}

func (r *vpcSecurityGroupsResource) bindingReader(target clusterTarget, vpc string) stateRead[vpcapi.BindingObservation] {
	return func(ctx context.Context) (*vpcapi.BindingObservation, *http.Response, []byte, error) {
		return sdkHTTPReader(r.bindingWatch(target, vpc, nil).Reader(true))(ctx)
	}
}

func (r *vpcSecurityGroupsResource) waitForBinding(ctx context.Context, watch *vpcapi.BindingWatch) error {
	return vpcStates.awaitSettled(ctx, r.meta.Wait, "the VPC's security group binding to be rendered", sdkHTTPReader(watch.Reader(false)))
}

func vpcDependency(meta *Meta, target clusterTarget, vpc string) dependency {
	client := meta.vpcScope().Client
	return vpcRenderDependency(vpc, client.LifecycleReader(target.region, target.project, vpc))
}

func vpcRenderDependency(vpc string, read vpcapi.LifecycleReader) dependency {
	return dependency{
		name: fmt.Sprintf("the VPC %q", vpc),
		busy: vpcRenderingStates,
		state: func(ctx context.Context) (string, bool, error) {
			state, reported, answer, err := read(ctx)
			_, _, err = sdkHTTPResult(answer, err)
			return state, reported, err
		},
	}
}

var vpcSettleTable, vpcRenderingStates = vpcBindingStates()

func vpcBindingStates() (stateTable, []string) {
	rules := map[vpcapi.BindingPhase]stateRule{
		vpcapi.BindingActive:    {verdict: settled},
		vpcapi.BindingRendering: {verdict: keepWaiting},
		vpcapi.BindingDeleting:  {verdict: keepWaiting},
		vpcapi.BindingFailed:    {verdict: failsTerminally, detail: true},
	}
	table := stateTable{missing: stateRule{verdict: settled}, states: make(map[string]stateRule)}
	var rendering []string
	for state := range vpcapi.BindingStates() {
		phase := vpcapi.BindingPhaseOf(state)
		table.states[state] = rules[phase]
		if phase == vpcapi.BindingRendering {
			rendering = append(rendering, state)
		}
	}
	slices.Sort(rendering)
	return table, rendering
}

var vpcStates = stateKind[vpcapi.BindingObservation]{
	name:   "VPC",
	uid:    func(v vpcapi.BindingObservation) string { return uidOf(v.UID) },
	state:  vpcapi.BindingObservation.LifecycleState,
	detail: vpcapi.BindingObservation.FailureDetail,
	settle: vpcSettleTable,
}
