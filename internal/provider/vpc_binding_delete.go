package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
)

func (r *vpcSecurityGroupsResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	defer syncIdentity(ctx, r.meta, resp.Identity, &resp.Diagnostics, &resp.State)
	var state vpcSecurityGroupsModel
	ctx, cancel, target, ok := r.scopedOps().begin(ctx, scopedOperation{get: req.State.Get, limit: timeouts.Value.Delete}, &state, &resp.Diagnostics)
	if !ok {
		return
	}
	defer cancel()
	vpc := state.VPC.ValueString()
	resp.Diagnostics.Append(restoreUID(ctx, state.UID.ValueString(), req.Private)...)
	identity := deleteIdentity{id: vpc, uid: heldUID(ctx, req.Private), binding: true}

	// Held from the read to the write, busy wait included, or a write let in between would be wiped.
	release := vpcBindingsOf(r.meta).hold(target, vpc)
	defer release()

	watch := r.bindingWatch(target, vpc, nil)
	got := readBindingForDelete(ctx, watch, identity, &resp.Diagnostics)
	if got == nil {
		return
	}
	live := got.Groups
	lastRead, diags := lastReadBinding(ctx, state)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	own, _ := bindingWriteKey.get(ctx, req.Private)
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
	if leaveBindingInPlace(&resp.Diagnostics, verdict, vpc, live, lastRead) {
		return
	}

	if identity.uid == "" {
		resp.Diagnostics.AddError("Cannot confirm the VPC binding", errMissingHeldUID(scopedImportID(target)("<vpc>"), "vpc").Error())
		return
	}
	owned := vpcStates.deleteTarget(identity, r.bindingReader(target, vpc, true))
	owned.same = sameBinding(live)
	verify := verifyBinding(owned)
	restored, restoreDiags := r.restoreDefaultBinding(ctx, bindingVPC{target: target, id: vpc}, live, watch,
		bindingCheck{write: verify, resend: verify})
	resp.Diagnostics.Append(restoreDiags...)
	if restored {
		release()
		if err := r.waitForBinding(ctx, watch); err != nil && !errors.Is(err, k0rdent.ErrNotFound) {
			addWaitError(&resp.Diagnostics, "The VPC did not settle after its groups were detached", err)
		}
	}
}

func readBindingForDelete(ctx context.Context, watch *vpcapi.BindingWatch, identity deleteIdentity, diags *diag.Diagnostics) *vpcapi.BindingObservation {
	// A sparse read can refresh state, but a detach needs the live group list.
	got, httpResp, raw, err := sdkHTTPReader(watch.Reader(true))(ctx)
	switch {
	case isNotFound(httpResp, raw):
		return nil
	case got == nil:
		addAPIError(diags, "read the VPC before returning it to its default security group", httpResp, raw, err)
		return nil
	}
	if moved := identity.check(vpcStates.name, uidOf(got.UID)); moved != nil {
		addDeleteError(ctx, diags, "Could not read the VPC before returning it to its default security group", moved)
		return nil
	}
	if phase, _ := got.LifecycleState(); goingAway(phase) {
		return nil // Its groups go with it, and it takes no write any more.
	}
	return got
}

func leaveBindingInPlace(diags *diag.Diagnostics, verdict bindingVerdict, vpc string, live, lastRead []string) bool {
	switch {
	case len(live) == 0:
		return true
	case verdict == bindingNewerUnobserved:
		diags.AddWarning(
			"Left the VPC binding after a newer write",
			redactDiagnosticText(fmt.Sprintf("The platform accepted a newer binding on %q earlier in this apply "+
				"but the provider could not confirm it. This destroy left the live binding in place.", vpc)),
		)
		return true
	case verdict == bindingNewer:
		diags.AddWarning(
			"Left the newer binding on the VPC",
			redactDiagnosticText(fmt.Sprintf("%q holds %s, which a newer instance of this resource wrote earlier in this "+
				"apply. That's how `create_before_destroy` runs a replacement: the new binding is "+
				"written first and the old one is destroyed after. Clearing it would have taken the "+
				"new groups off and put the VPC's DEFAULT group back on, so the old binding was only "+
				"dropped from state.", vpc, groupList(live))),
		)
		return true
	case verdict == bindingChanged:
		warnChangedBinding(diags, vpc, live, lastRead)
		return true
	}
	return false
}

func (r *vpcSecurityGroupsResource) restoreDefaultBinding(ctx context.Context, at bindingVPC,
	live []string, watch *vpcapi.BindingWatch, check bindingCheck) (bool, diag.Diagnostics) {
	target, vpc := at.target, at.id
	var diags diag.Diagnostics
	const action = "return the VPC to its default security group"
	// Checked before the write. The refusal is handled below too, for a read that couldn't tell.
	pages := cappedPager(OffsetPageLimit)
	if defaultGroupStatus(watch.HasDefaultGroup(ctx, pages.size, pages.maxPages)) == defaultGroupMissing {
		r.leaveBound(target, vpc, live, &diags)
		return false, diags
	}

	if r.beforeClear != nil {
		r.beforeClear()
	}
	sent := r.sendBinding(ctx, at, nil, watch, check)
	switch {
	case errors.Is(sent.answer.err, errDeleteTargetGone):
		return false, diags
	case reportBindingWriteError(ctx, &diags, sent.answer.err, vpc):
		return false, diags
	case refusedForNoDefault(sent.answer.response, sent.answer.body):
		r.leaveBound(target, vpc, live, &diags)
		return false, diags
	}
	admitted := sent.admitted(&diags, action, func(answer sdkHTTPAnswer) {
		if !isNotFound(answer.response, answer.body) {
			addAPIError(&diags, action, answer.response, answer.body, answer.err)
		}
	})
	return admitted, diags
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
