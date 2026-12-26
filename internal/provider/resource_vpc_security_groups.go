package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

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
	resourceConfig

	// beforeClear is a test seam that runs in Delete between the read and the clear.
	beforeClear func()
	// afterBindingWrite runs before an accepted write is recorded in the ledger.
	afterBindingWrite func()
}

type vpcSecurityGroupsModel struct {
	UID            types.String   `tfsdk:"uid"`
	VPC            types.String   `tfsdk:"vpc"`
	Region         types.String   `tfsdk:"region"`
	Project        types.String   `tfsdk:"project"`
	SecurityGroups types.List     `tfsdk:"security_groups"`
	Attached       types.List     `tfsdk:"attached"`
	State          types.String   `tfsdk:"state"`
	Timeouts       timeouts.Value `tfsdk:"timeouts"`
}

func (r *vpcSecurityGroupsResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = ResourceName(vpcSecurityGroupsResourceSuffix)
}

func (r *vpcSecurityGroupsResource) UpgradeState(context.Context) map[int64]resource.StateUpgrader {
	return stateHistories[vpcSecurityGroupsResourceSuffix].upgraders()
}

func (r *vpcSecurityGroupsResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	ops := scopedOps[vpcSecurityGroupsModel, vpcapi.BindingObservation]{meta: r.meta, states: vpcStates, read: r.read}
	_, current, kept := ops.refresh(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	if !kept || current.State.ValueString() == failedState {
		resp.Diagnostics.Append(clearBindingRender(ctx, resp.Private)...)
		return
	}
	accepted, known := bindingTargetKey.get(ctx, req.Private)
	if !known || current.State.ValueString() != settledState || current.UID.ValueString() == "" || current.UID.ValueString() != heldUID(ctx, req.Private) {
		return
	}
	groups, d := types.ListValueFrom(ctx, types.StringType, accepted.Groups)
	resp.Diagnostics.Append(d...)
	// Keep divergent renders pending so apply verifies the settled list
	// and reports the mismatch before considering another POST.
	if !d.HasError() && accepted.VPC == current.VPC.ValueString() && current.SecurityGroups.Equal(groups) {
		resp.Diagnostics.Append(clearBindingRender(ctx, resp.Private)...)
	}
}

func (m vpcSecurityGroupsModel) scoped() scopedFields {
	return scopedFields{m.Region, m.Project, m.VPC.ValueString(), m.UID.ValueString(), m.State, m.Timeouts, createSettlement{}, "", ""}
}

type vpcBindingScope struct{ Client *vpcapi.BindingWatch }

func (r *vpcSecurityGroupsResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.Append(importingKey.set(ctx, resp.Private, true)...)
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
	observed, diags := readObject(ctx, "VPC", sdkHTTPReader(watch.Reader(false)))
	if observed == nil {
		return vpcSecurityGroupsModel{}, false, diags
	}
	out := projectVPCBinding(ctx, at, prior, watch, *observed, &diags)
	return out, true, diags
}

func projectVPCBinding(ctx context.Context, at, prior vpcSecurityGroupsModel, watch *vpcapi.BindingWatch,
	observed vpcapi.BindingObservation, diags *diag.Diagnostics) vpcSecurityGroupsModel {
	mode := vpcapi.BindingExplicit
	switch {
	case prior.SecurityGroups.IsNull() || prior.SecurityGroups.IsUnknown():
		// Importing the VPC's own default group records an empty configured list.
		mode = vpcapi.BindingInfer
	case len(prior.SecurityGroups.Elements()) == 0:
		mode = vpcapi.BindingDefault
	}
	binding := watch.DescribeBinding(ctx, observed, mode)
	out := prior
	out.VPC = types.StringValue(at.VPC.ValueString())
	out.Attached = bindingGroupList(ctx, binding.Attached, diags)
	out.SecurityGroups = bindingGroupList(ctx, binding.Configured, diags)
	out.State = enumOrNull(binding.State)
	out.UID = uidValue(binding.UID)
	if err := binding.DefaultLookupError; err != nil {
		_, _, cause := sdkHTTPResult(behavior.Response{}, err)
		addWaitError(diags, "Could not read a security group attached to the VPC", cause)
	}
	return out
}

func (r *vpcSecurityGroupsResource) bindingWatch(target clusterTarget, vpc string, uid *uuid.UUID) *vpcapi.BindingWatch {
	return r.meta.vpcScope().Client.WatchBinding(target.region, target.project, vpc, uid)
}

func (r *vpcSecurityGroupsResource) bindingReader(target clusterTarget, vpc string) stateRead[vpcapi.BindingObservation] {
	// Compare each read with the original state in deleteTarget. Reusing
	// a watch here would hide the replacement UID behind an SDK error.
	return checkedRead(target, vpc, sdkHTTPReader(func(ctx context.Context) (*vpcapi.BindingObservation, behavior.Response, error) {
		row, answer, err := r.bindingWatch(target, vpc, nil).Read(ctx, true)
		if err != nil || row == nil {
			return nil, answer, err
		}
		if row.Id != vpc {
			return nil, answer, errors.New("cannot confirm the requested VPC ID")
		}
		observed := vpcapi.ObserveBinding(*row)
		return &observed, answer, nil
	}))
}

func verifyBinding(owned deleteTarget[vpcapi.BindingObservation]) writePermit {
	return func(ctx context.Context) error {
		row, gone, err := owned.current(ctx)
		switch {
		case gone:
			return errDeleteTargetGone
		case err != nil:
			return err
		case row != nil && vpcapi.BindingPhaseOf(stateString(row.State)) == vpcapi.BindingRendering:
			return errVPCRendering
		case row == nil || !takesBinding(stateString(row.State)):
			return errors.New("cannot confirm a settled VPC with the recorded ID and UID")
		}
		return nil
	}
}

var errVPCRendering = errors.New("another security group change to the VPC is still being applied")

// takesBinding is SetVPCSecurityGroups' own guard. A binding that failed to
// render is repaired by the next one.
func takesBinding(state string) bool { return state == settledState || state == failedState }

const bindingRenderWait = "the VPC's security group binding to be rendered"

func (r *vpcSecurityGroupsResource) waitForBinding(ctx context.Context, watch *vpcapi.BindingWatch) error {
	return vpcStates.awaitSettled(ctx, r.meta.Wait, bindingRenderWait, sdkHTTPReader(watch.Reader(false)))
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

func checkBindingWriteTarget(target clusterTarget, vpc string, watch *vpcapi.BindingWatch, verify func(context.Context) error) writePermit {
	return func(ctx context.Context) error {
		if verify != nil {
			// This last observation also checks the groups before a detach.
			return verify(ctx)
		}
		row, answer, err := watch.Read(ctx, false)
		if err != nil {
			return err
		}
		if row == nil || !watch.HasUID() || row.Id != vpc || !takesBinding(stateString(row.State)) {
			return errors.New("cannot confirm a settled VPC with the recorded ID and UID")
		}
		return checkWire(ctx, target, vpc, answer.Body, answer.HTTP)
	}
}

type bindingTarget struct {
	VPC    string
	Groups []string
}

var bindingTargetKey = privateKey[bindingTarget]{"binding_target", "the accepted VPC binding"}

func clearBindingRender(ctx context.Context, private privateWriter) diag.Diagnostics {
	ds := bindingRenderKey.clear(ctx, private)
	ds.Append(bindingTargetKey.clear(ctx, private)...)
	return ds
}

func bindingGroupList(ctx context.Context, groups []string, diags *diag.Diagnostics) types.List {
	list, d := types.ListValueFrom(ctx, types.StringType, groups)
	diags.Append(d...)
	return list
}

var bindingRenderKey = privateKey[bool]{"binding_render", "the unfinished binding render"}

type bindingApplyState struct {
	state       *tfsdk.State
	private     privateReadWriter
	diagnostics *diag.Diagnostics
}

type bindingVPC struct {
	target clusterTarget
	id     string
}

func reportBindingWriteRefusal(diags *diag.Diagnostics, what apiCall, target clusterTarget, vpc string, answer sdkHTTPAnswer) {
	refusal := apiErrorOf(answer.response, answer.body)
	if localVPC.addMissingVPCError(diags, what, target, refusal, vpc) {
		return
	}
	addAPIError(diags, what, answer.response, answer.body, answer.err)
	if refusal != nil && refusal.HasReason("CONFLICT_IMMUTABLE") {
		diags.AddWarning(
			"Check the VPC's fabric backend",
			fmt.Sprintf("Only a VPC on the `nico` backend can carry security groups; attaching "+
				"is refused on any other. Read `backend` on `%s` for %q before retrying.",
				ResourceName(vpcDataSourceSuffix), vpc),
		)
	}
}
