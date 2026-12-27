package provider

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"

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
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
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
