package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

func (r *vpcSecurityGroupsResource) resumeBindingRender(ctx context.Context, plan vpcSecurityGroupsModel,
	result bindingApplyState, watch *vpcapi.BindingWatch, held string) (vpcSecurityGroupsModel, bool) {
	dst, private, diags := result.state, result.private, result.diagnostics
	accepted, known := bindingTargetKey.get(ctx, private)
	expected := plan
	if known {
		expected.SecurityGroups = bindingGroupList(ctx, accepted.Groups, diags)
	}
	// The refresh can still show the old groups. Compare the settled
	// observation to what the POST requested, before considering an edit.
	out, found := r.waitForRender(ctx, expected, watch, false, diags)
	if !found {
		return out, false
	}
	if known {
		expected.VPC = types.StringValue(accepted.VPC)
	}
	if !confirmedBinding(expected, out, held, diags) {
		if out.State.ValueString() == settledState && held != "" && out.UID.ValueString() == held && out.VPC.Equal(expected.VPC) {
			// A confirmed divergent render ends the wait. Preserve its
			// accepted target and surface drift for the next explicit plan.
			diags.Append(bindingRenderKey.clear(ctx, private)...)
			diags.Append(dst.Set(ctx, &out)...)
		}
		return out, false
	}
	diags.Append(clearBindingRender(ctx, private)...)
	diags.Append(dst.Set(ctx, &out)...)
	return out, !plan.SecurityGroups.Equal(out.SecurityGroups) && !diags.HasError()
}

// lookBeforeBinding reads the VPC before the first write and returns a watch
// on its UID, or nil if the write can't proceed. The VPC must exist and match
// any UID recorded in the plan. The configuration needn't prove
// ownership of the VPC.
func (r *vpcSecurityGroupsResource) lookBeforeBinding(ctx context.Context, at bindingVPC, planned types.String, diags *diag.Diagnostics) *vpcapi.BindingWatch {
	watch := r.bindingWatch(at.target, at.id, nil)
	got, response, raw, err := sdkHTTPReader(watch.Reader(false))(ctx)
	switch {
	case isNotFound(response, raw):
		at.addMissing(diags)
		return nil
	case got == nil:
		addAPIError(diags, "read the VPC before attaching security groups to it", response, raw, err)
		return nil
	}
	uid := uidOf(got.UID)
	if uid == "" {
		at.addNoUID(diags)
		return nil
	}
	if planned.ValueString() != "" && uid != planned.ValueString() {
		at.addAnother(diags, "The plan showed", planned.ValueString(), uid)
		return nil
	}
	state, _ := got.LifecycleState()
	if goingAway(state) {
		at.addGoingAway(diags, state)
		return nil
	}
	if vpcapi.BindingPhaseOf(state) != vpcapi.BindingRendering {
		return watch
	}
	// The platform rejects bindings while the VPC is being created or changed.
	last, err := vpcStates.awaitObservation(ctx, r.meta.Wait, bindingRenderWait, sdkHTTPReader(watch.Reader(false)))
	if last != nil && refusedByPlatform(err) {
		if phase, _ := last.LifecycleState(); phase == failedState {
			// A new binding can follow a failed change on the same VPC.
			return watch
		}
	}
	if err != nil {
		addWaitError(diags, notBound+" because it didn't settle", err)
		return nil
	}
	return watch
}

type bindingOrigin struct {
	updating  bool
	repairing bool
	lastRead  []string
}

func (r *vpcSecurityGroupsResource) submitBinding(ctx context.Context, at bindingVPC,
	groups []string, from bindingOrigin, watch *vpcapi.BindingWatch) (bindingSubmission, string) {
	target, vpc := at.target, at.id
	identity := deleteIdentity{id: vpc, uid: uidOf(watch.UID())}
	owned := vpcStates.deleteTarget(identity, r.bindingReader(target, vpc, from.updating))
	owned.same = sameBinding(from.lastRead)
	if from.updating && owned.same == nil {
		owned.same = trackBindingBeforeUpdate()
	}
	verify := verifyBinding(owned)
	check := bindingCheck{write: verify, resend: verify}
	if !from.updating {
		check.resend = watch.Confirm
	}
	// Held from the write to its record, so an older instance's destroy sees both or neither.
	ledger := vpcBindingsOf(r.meta)
	release := ledger.hold(target, vpc)
	defer release()
	sent := r.recoverBinding(ctx, groups, watch, r.sendBinding(ctx, at, groups, watch, check), from.updating)
	if sent.accepted && r.afterBindingWrite != nil {
		r.afterBindingWrite()
	}
	return sent, sent.remember(ledger, target, vpc)
}

func checkBindingWrite(diags *diag.Diagnostics, action apiCall, at bindingVPC, sent bindingSubmission, expectedUID string, from bindingOrigin) bool {
	target, vpc := at.target, at.id
	err := sent.answer.err
	if sent.accepted && (sent.receiptUID != nil || sent.groups != nil) {
		err = (deleteIdentity{id: vpc, uid: expectedUID}).check("VPC", uidOf(sent.receiptUID))
	}
	if !from.updating && at.reportNotBound(diags, sent, err) {
		return false
	}
	var stale changedBindingError
	if errors.As(err, &stale) {
		reportBindingUpdateChange(diags, vpc, from.repairing, sent.posted)
		return false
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

func reportBindingUpdateChange(diags *diag.Diagnostics, vpc string, repairing, posted bool) {
	const next = "Check which groups are attached and include any you want to keep in your configuration. " +
		"Then run `terraform plan -out=vpc-binding.tfplan` and `terraform apply vpc-binding.tfplan`."
	switch {
	case posted:
		diags.AddError("The VPC's security groups changed before the update could be retried",
			"The provider already sent an update request. A later read showed different groups, so the provider stopped before sending another update. "+next)
	case repairing:
		addStaleRepair(diags, vpcStates.name, vpc)
	default:
		diags.AddError("The VPC's security groups differ from the last read", "No update was sent. "+next)
	}
}

func setPendingBinding(ctx context.Context, result bindingApplyState, plan vpcSecurityGroupsModel, target clusterTarget, groups []string) {
	dst, diags := result.state, result.diagnostics
	diags.Append(dst.SetAttribute(ctx, path.Root("vpc"), plan.VPC.ValueString())...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameRegion), target.region)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameProject), target.project)...)
	diags.Append(dst.SetAttribute(ctx, path.Root(nameSecurityGroups), plan.SecurityGroups)...)
	if groups != nil {
		accepted := bindingGroupList(ctx, groups, diags)
		diags.Append(dst.SetAttribute(ctx, path.Root("attached"), accepted)...)
	}
}

func confirmedBinding(expected, out vpcSecurityGroupsModel, held string, diags *diag.Diagnostics) bool {
	if out.State.ValueString() != settledState || held == "" || out.UID.ValueString() != held || !out.VPC.Equal(expected.VPC) {
		diags.AddError("Could not confirm the pending VPC binding", "Wait for the same VPC to report its UID and active state, then plan again.")
		return false
	}
	if !out.SecurityGroups.Equal(expected.SecurityGroups) {
		diags.AddError("The VPC binding differs from the accepted request", "The VPC settled with different security groups. Check the current binding and plan again before making another change.")
		return false
	}
	return true
}

func (r *vpcSecurityGroupsResource) bindingWatchForWrite(ctx context.Context, at bindingVPC,
	held string, updating bool, diags *diag.Diagnostics) *vpcapi.BindingWatch {
	target, vpc := at.target, at.id
	if updating && held == "" {
		diags.AddError("Cannot confirm the VPC binding", errMissingProof.Error())
		return nil
	}
	if !updating {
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

const bindingKind = "VPC security group binding"

// taintedBindingAfterFailedRead leaves out an answer that names another VPC,
// which arrives as a 200 the binding client refused.
func taintedBindingAfterFailedRead(diags diag.Diagnostics, err error) diag.Diagnostics {
	apiErr, answered := errors.AsType[*k0rdent.APIError](err)
	if !failedReadOf(err) || answered && apiErr.StatusCode == http.StatusOK {
		return diags
	}
	return taintedAfterFailedRead(diags, bindingKind, ResourceName(vpcSecurityGroupsResourceSuffix))
}

func (r *vpcSecurityGroupsResource) waitForRender(ctx context.Context, plan vpcSecurityGroupsModel, watch *vpcapi.BindingWatch, creating bool, diags *diag.Diagnostics) (vpcSecurityGroupsModel, bool) {
	read := sdkHTTPReader(watch.Reader(false))
	poll := ctx
	if creating {
		poll = createPollContext(ctx)
	}
	rendered, err := vpcStates.awaitObservation(poll, r.meta.Wait, bindingRenderWait, read)
	if err != nil {
		var stopped diag.Diagnostics
		addWaitError(&stopped, "The VPC did not settle after the security groups were attached", err)
		if creating {
			stopped = taintedBindingAfterFailedRead(stopped, err)
		}
		diags.Append(stopped...)
		return vpcSecurityGroupsModel{}, false
	}

	// The watch checks the UID again at readback. Only the observation
	// that ended the wait can confirm which groups this request rendered.
	current, ds := readObject(ctx, "VPC", func(ctx context.Context) (*vpcapi.BindingObservation, *http.Response, []byte, error) {
		got, response, raw, readErr := read(ctx)
		err = readErr
		return got, response, raw, readErr
	})
	if creating {
		ds = taintedBindingAfterFailedRead(ds, err)
	}
	diags.Append(ds...)
	if current == nil {
		if !diags.HasError() {
			diags.AddError("The VPC could not be read back",
				fmt.Sprintf("The security groups were attached to %q and reading it afterwards answered 404.", plan.VPC.ValueString()))
		}
		return vpcSecurityGroupsModel{}, false
	}
	out := projectVPCBinding(ctx, plan, plan, watch, *rendered, diags)
	return out, !diags.HasError()
}
