package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func (o scopedOps[M, B]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) (M, bool) {
	defer recordOptIn(ctx, req.State, &resp.State, &resp.Diagnostics)
	defer syncIdentity(ctx, o.meta, resp.Identity, &resp.Diagnostics, &resp.State, &req.State)
	defer recordOwnership(ctx, resp.Private, &resp.State, &resp.Diagnostics)
	_, state, kept := o.refresh(ctx, req, resp)
	return state, kept
}

func (o scopedOps[M, B]) refresh(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) (prior, state M, kept bool) {
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return prior, state, false
	}
	p := prior.scoped()
	target, ok := resolveScope(o.meta, p.region, p.project, &resp.Diagnostics)
	if !ok {
		return prior, state, false
	}
	defer o.meta.countRefresh(ctx, p.uid, req, resp)()
	defer o.meta.expectPlan(ctx, o.addressed, resp)
	importing := explicitImport(ctx, req.Private)
	state, found, diags := o.read(ctx, target, prior, prior)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return prior, state, false
	}
	if !found {
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		resp.State.RemoveResource(ctx)
		return prior, state, false
	}
	if !importing && heldUID(ctx, req.Private) == "" && p.uid == "" {
		resp.Diagnostics.AddWarning("Ownership is missing", errMissingHeldUID(o.importIDFormat(target), "id").Error())
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
		return prior, state, false
	}
	read := state.scoped()
	if !o.confirmRefresh(ctx, resp, prior, read, importing) {
		return prior, state, false
	}
	if !importing && !o.checkPublicUID(ctx, req, resp, prior, read) {
		return prior, state, false
	}
	if !confirmRead(ctx, req.Private, resp, o.states.name, p.id, read.uid) {
		if resp.State.Raw.IsNull() {
			resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
		}
		return prior, state, false
	}
	if createUnsettled(ctx, req.Private) {
		o.refreshUnsettled(ctx, read.settlement, resp)
	}
	o.recordRefresh(ctx, resp, state, p.id, importing)
	return prior, state, true
}

func (o scopedOps[M, B]) recordRefresh(ctx context.Context, resp *resource.ReadResponse, state M, priorID string, importing bool) {
	read := state.scoped()
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	// An explicit import supplies the ID on a sparse read. Writes still
	// require a fresh response naming both the ID and the UID.
	if importing && read.id == "" {
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), priorID)...)
	}
}

func (o scopedOps[M, B]) confirmRefresh(ctx context.Context, resp *resource.ReadResponse, prior M, read scopedFields, importing bool) bool {
	importByUID := importing && read.id == "" && read.uid != ""
	if read.id != prior.scoped().id && !importByUID {
		resp.Diagnostics.AddError("Unexpected object ID", errMissingProof.Error())
		return false
	}
	if importing && read.uid != "" {
		resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
	}
	return !resp.Diagnostics.HasError()
}

func (o scopedOps[M, B]) checkPublicUID(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, prior M, read scopedFields) bool {
	p := prior.scoped()
	if p.uid != "" && heldUID(ctx, req.Private) == "" {
		if read.uid == "" {
			resp.Diagnostics.AddWarning("Cannot confirm the UID", errMissingProof.Error())
			resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
			return false
		}
		if p.uid != read.uid {
			addAnotherObject(&resp.Diagnostics, o.states.name, p.id, p.uid, read.uid)
			resp.State.RemoveResource(ctx)
			droppedFor.Store(foundInstead{p.id, read.uid}, p.uid)
			resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
			return false
		}
	}

	return true
}

func observedSettlement[B any](k stateKind[B], body B) createSettlement {
	name, reported := k.state(body)
	if !reported || name == "" {
		return createSettlement{failure: unknownStateError(k.name, name)}
	}
	outcome, failure := k.decide(k.settle, body)
	return createSettlement{name, outcome, failure}
}

func (o scopedOps[M, B]) refreshUnsettled(ctx context.Context, current createSettlement, resp *resource.ReadResponse) {
	name, outcome := current.name, current.outcome
	switch {
	case name == stateDeleting:
		warnCreateTeardown(&resp.Diagnostics)
	case outcome == settled || outcome == failsProvisionally || outcome == failsTerminally:
		resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
	}
}
