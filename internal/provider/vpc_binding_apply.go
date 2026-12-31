package provider

import (
	"cmp"
	"context"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

func (r *vpcSecurityGroupsResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	op := scopedOperation{get: req.Plan.Get, limit: timeouts.Value.Create}
	r.apply(ctx, op, bindingApplyState{&resp.State, resp.Private, &resp.Diagnostics}, nil, nil)
	if !resp.State.Raw.IsNull() {
		resp.Diagnostics = taintedWithoutToken(resp.Diagnostics, bindingKind, ResourceName(vpcSecurityGroupsResourceSuffix))
	}
}

func (r *vpcSecurityGroupsResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	defer recordUpdatedOwnership(ctx, resp)
	prior := decodeModel[vpcSecurityGroupsModel](ctx, req.State.Get, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(restoreUID(ctx, prior.UID.ValueString(), req.Private, resp.Private)...)
	op := scopedOperation{get: req.Plan.Get, limit: timeouts.Value.Update}
	r.apply(ctx, op, bindingApplyState{&resp.State, resp.Private, &resp.Diagnostics}, &prior, req.Private)
}

func (r *vpcSecurityGroupsResource) scopedOps() scopedOps[vpcSecurityGroupsModel, vpcapi.BindingObservation] {
	return scopedOps[vpcSecurityGroupsModel, vpcapi.BindingObservation]{meta: r.meta, states: vpcStates}
}

func (r *vpcSecurityGroupsResource) apply(ctx context.Context, op scopedOperation, result bindingApplyState,
	prior *vpcSecurityGroupsModel, previous privateState) {
	private, diags := result.private, result.diagnostics
	var plan vpcSecurityGroupsModel
	ctx, cancel, target, ok := r.scopedOps().begin(ctx, op, &plan, diags)
	if !ok {
		return
	}
	defer cancel()
	if !r.confirmBindingUpdate(ctx, target, prior, previous, diags) {
		return
	}

	vpc := plan.VPC.ValueString()
	at := bindingVPC{target: target, id: vpc}
	startWatch := func() (*vpcapi.BindingWatch, string) {
		held := cmp.Or(heldUID(ctx, previous), heldUID(ctx, private))
		return r.bindingWatchForWrite(ctx, at, held, prior != nil, diags), held
	}
	if pending, _ := bindingRenderKey.get(ctx, private); pending {
		watch, held := startWatch()
		if watch == nil {
			return
		}
		settled, proceed := r.resumeBindingRender(ctx, plan, result, watch, held)
		if !proceed {
			return
		}
		if prior != nil {
			prior = &settled
		}
	}

	// Never nil: an omitted securityGroups is a 422, not "change nothing".
	groups := []string{}
	diags.Append(plan.SecurityGroups.ElementsAs(ctx, &groups, false)...)
	if diags.HasError() {
		return
	}

	watch, _ := startWatch()
	if prior == nil && watch != nil {
		watch = r.lookBeforeBinding(ctx, at, plan.UID, diags)
	}
	if watch == nil {
		return
	}
	from, ds := bindingUpdateOrigin(ctx, prior)
	diags.Append(ds...)
	if diags.HasError() {
		return
	}
	r.writeBinding(ctx, at, groups, from, watch, result, plan)
}

func (r *vpcSecurityGroupsResource) writeBinding(ctx context.Context, at bindingVPC, groups []string, from bindingOrigin,
	watch *vpcapi.BindingWatch, result bindingApplyState, plan vpcSecurityGroupsModel) {
	private, diags := result.private, result.diagnostics
	const action = "attach the security groups to the VPC"
	sent, token := r.submitBinding(ctx, at, groups, from, watch)
	if !checkBindingWrite(diags, action, at, sent, uidOf(watch.UID()), from) {
		return
	}

	// The 202 committed the binding, so state records it before the wait.
	diags.Append(recordUID(ctx, private, uidOf(watch.UID()))...)
	diags.Append(bindingWriteKey.set(ctx, private, token)...)
	setPendingBinding(ctx, result, plan, at.target, sent.groups)
	diags.Append(bindingRenderKey.set(ctx, private, true)...)
	diags.Append(bindingTargetKey.set(ctx, private, bindingTarget{VPC: at.id, Groups: groups})...)
	if diags.HasError() {
		return
	}

	r.finishBindingApply(ctx, plan, result, watch, !from.updating)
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

func (r *vpcSecurityGroupsResource) finishBindingApply(ctx context.Context, plan vpcSecurityGroupsModel,
	result bindingApplyState, watch *vpcapi.BindingWatch, creating bool) {
	dst, private, diags := result.state, result.private, result.diagnostics
	vpc := plan.VPC.ValueString()
	out, found := r.waitForRender(ctx, plan, watch, creating, diags)
	if !found {
		return
	}
	acceptedUID := uidOf(watch.UID())
	if moved := (deleteIdentity{id: vpc, uid: acceptedUID, binding: true}).check("VPC", out.UID.ValueString()); moved != nil {
		diags.AddError("The VPC changed while its security groups were being attached",
			redactDiagnosticText(moved.Error()+". The accepted VPC's uid remains in private state, and the "+
				"read-back did not replace the partial state."))
		return
	}
	if !confirmedBinding(plan, out, acceptedUID, diags) {
		return
	}
	diags.Append(dst.Set(ctx, &out)...)
	if creating {
		diags.Append(recordUID(ctx, private, out.UID.ValueString())...)
		// The plan can't warn about a VPC it didn't know yet.
		if r.scopedDefaultGroup(ctx, out.VPC, out.Region, out.Project) == defaultGroupMissing {
			warnNoDefaultOnCreate(diags, out.VPC.ValueString())
		}
	}
	if !diags.HasError() {
		diags.Append(clearBindingRender(ctx, private)...)
	}
}

func bindingUpdateOrigin(ctx context.Context, prior *vpcSecurityGroupsModel) (bindingOrigin, diag.Diagnostics) {
	if prior == nil {
		return bindingOrigin{}, nil
	}
	groups, diags := lastReadBinding(ctx, *prior)
	return bindingOrigin{updating: true, repairing: prior.State.ValueString() == failedState, lastRead: groups}, diags
}
