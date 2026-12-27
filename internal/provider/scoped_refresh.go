package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func (o scopedOps[M, B]) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) (M, bool) {
	defer rememberRefreshedCreateID(ctx, req, resp, o.meta, o.states.resource)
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
	defer o.meta.countRefresh(ctx, p.uid, req, resp)()
	target, ok := resolveScope(o.meta, p.region, p.project, &resp.Diagnostics)
	if !ok {
		return prior, state, false
	}
	importing := explicitImport(ctx, req.Private)
	_, unproven := unprovenCreate(ctx, req.Private)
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
	if !importing && !unproven && heldUID(ctx, req.Private) == "" && p.uid == "" {
		resp.Diagnostics.AddWarning("Ownership is missing", errMissingProof.Error())
		resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
		resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
		return prior, state, false
	}
	read := state.scoped()
	create := newUnprovenCreateID(ctx, req.Private, o.states.name, o.states.resource, p.id)
	if !o.confirmRefresh(ctx, req, resp, prior, state, importing) {
		return prior, state, false
	}
	if !importing && !o.checkPublicUID(ctx, req, resp, prior, read) {
		return prior, state, false
	}
	if !create.confirmRead(ctx, req.Private, resp, read.id, read.uid) {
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
	// A list read has no private data for recordOwnership to copy from.
	if importing && o.stateTags != nil {
		token, _ := o.stateTags(state)
		resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(tokenDigestAttribute), tokenDigest(token))...)
	}
}

func (o scopedOps[M, B]) confirmRefresh(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, prior, state M, importing bool) bool {
	read := state.scoped()
	importByUID := importing && read.id == "" && read.uid != ""
	if _, recovering := unprovenCreate(ctx, req.Private); !recovering && read.id != prior.scoped().id && !importByUID {
		resp.Diagnostics.AddError("Unexpected object ID", errMissingProof.Error())
		return false
	}
	if importing && read.uid != "" {
		resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
	}
	if o.stateTags != nil && importing {
		token, receipt := o.stateTags(state)
		pinCreate(ctx, resp.Private, read.uid, token, receipt, &resp.Diagnostics)
		if _, exists := ownershipReceiptKey.get(ctx, req.Private); !exists {
			recordOwnershipReceipt(ctx, resp.Private, receipt, &resp.Diagnostics)
		}
	}
	if o.stateTags != nil && !importing {
		return o.checkRefreshTags(ctx, req, resp, prior, state)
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
			addAnotherObject(&resp.Diagnostics, o.states.name, p.id, p.uid, read.uid, true)
			resp.State.RemoveResource(ctx)
			droppedFor.Store(foundInstead{p.id, read.uid}, p.uid)
			resp.Diagnostics.Append(unsettledCreateKey.clear(ctx, resp.Private)...)
			return false
		}
	}

	return true
}

func (o scopedOps[M, B]) checkRefreshTags(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse, prior, state M) bool {
	proof := proofFor(o.stateTags(state))
	read := state.scoped()
	s := prior.scoped()
	pin := scopedPin(ctx, req.Private, clusterTarget{}, s)

	if pin.uid != "" && pin.uid == read.uid && pin.matchTags(proof) != nil {
		pin.importID = o.importIDFormat(clusterTarget{region: s.region.ValueString(), project: s.project.ValueString()})
		recorded := prior
		if pin.onlyLostTags(proof) {
			recorded = state
		}
		pin.warnTagsChanged(&resp.Diagnostics, "The create token or receipt changed", proof)
		// Private state stays as it was, so every write still needs the
		// original evidence.
		resp.Diagnostics.Append(resp.State.Set(ctx, &recorded)...)
		return false
	}
	if pin.uid != "" && pin.uid == read.uid {
		resp.Diagnostics.Append(tagsKey.set(ctx, resp.Private, proof)...)
	}
	return !resp.Diagnostics.HasError()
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
