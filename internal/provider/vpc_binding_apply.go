package provider

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"

	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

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
