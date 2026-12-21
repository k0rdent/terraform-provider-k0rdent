package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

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
