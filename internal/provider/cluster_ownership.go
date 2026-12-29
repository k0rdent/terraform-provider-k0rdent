package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func clusterPin(ctx context.Context, private privateState, h heldCluster, state clusterModel) *objectPin {
	p := heldPin(ctx, private, h.target, h.id, h.uid)
	p.canAdoptOnly = true
	p.nextToken, _ = nextTokenKey.get(ctx, private)
	if p.learnToken {
		record := loadCreateRecord(ctx, private, h.uid)
		p.learnToken = record.TagDigest == ""
		if record.TagDigest != tokenDigest("") {
			p.proof.Token = record.TagDigest
		}
		if p.proof.Receipt == "" {
			p.proof.Receipt = state.CreateReceiptDigest.ValueString()
		}
		p.recallToken(state.CreateTokenDigest.ValueString())
	}
	return p
}

// refreshClusterPin reports whether to record the answer, and whether its tags
// still match the ownership evidence. A mismatch leaves that evidence as it was.
func (c clusterRefresh) refreshClusterPin(ctx context.Context, a clusterAnswer, importing bool) (record, owned bool) {
	h, prior, req, resp := c.h, c.prior, c.req, c.resp
	token, receipt := createTokenOf(&a.cluster.Tags), ownershipReceipt(&a.cluster.Tags)
	if a.uid == "" || a.cluster.Id != h.id {
		resp.Diagnostics.AddError("Cannot confirm the cluster ID and UID", errMissingProof.Error())
		return false, false
	}
	if !importing {
		proof, pin := proofFor(token, receipt), clusterPin(ctx, req.Private, h, prior)
		if pin.matchTags(proof) != nil {
			pin.warnTagsChanged(&resp.Diagnostics, "Cluster create token or receipt changed", proof)
			if pin.onlyLostTags(proof) {
				return true, false
			}
			resp.Diagnostics.Append(resp.State.Set(ctx, &prior)...)
			return false, false
		}
	}
	pinCreate(ctx, resp.Private, a.uid, token, receipt, &resp.Diagnostics)
	if next, waiting := nextTokenKey.get(ctx, req.Private); waiting && (importing || next == receiptDigest(token)) {
		resp.Diagnostics.Append(nextTokenKey.clear(ctx, resp.Private)...)
	}
	resp.Diagnostics.Append(importingKey.clear(ctx, resp.Private)...)
	return !resp.Diagnostics.HasError(), true
}

// Core can hide the old row during replacement. A read-only create cannot
// revoke that row's delete authority, even if both reads match.
func (r *clusterResource) requireAdoptionImport(ctx context.Context, h heldCluster, o *clusterCreateObservation, ds *diag.Diagnostics) {
	a := h.get(ctx)
	if !confirmClusterClaim(ctx, h, a, o.token, ds) {
		return
	}
	if ownershipReceipt(&a.cluster.Tags) != o.adoptedReceipt {
		ds.AddError("The cluster receipt changed", "Nothing was adopted. Plan again.")
		return
	}
	ds.AddError("Import the verified cluster before using adopt_only", fmt.Sprintf("A replacement could delete the same cluster. No new row was recorded. Check for an existing owner. If none exists, run `terraform import <address> %s`.", scopedImportID(h.target)(h.id)))
}

func (r *clusterResource) finishTransfer(ctx context.Context, h heldCluster, o *clusterCreateObservation, v *createVerdict, resp *resource.CreateResponse) {
	if !v.clear && !v.diagnostics.HasError() {
		pinCreate(ctx, resp.Private, h.uid, o.token, o.receipt, &resp.Diagnostics)
		return
	}
	if !o.transferSent {
		// Keep the specific refusal (including attribute diagnostics).
		// Advice about a retained row is inapplicable before transfer.
		var refusal diag.Diagnostics
		for _, d := range v.diagnostics.Errors() {
			if v.clear && d.Summary() != clusterCreateWaitSummary {
				refusal.Append(d)
			}
		}
		v.clear, v.state, v.diagnostics = true, "", refusal
		v.diagnostics.AddError("The cluster claim was refused", "No new state row was recorded. No transfer was sent. Check ownership and readiness before retrying.")
		return
	}
	a := h.get(ctx)
	if a.matchesClaim(h, o.token) && ownershipReceipt(&a.cluster.Tags) == o.adoptedReceipt && o.adoptedReceipt != o.receipt {
		v.clear, v.state = true, ""
		// The independent read makes the original refusal and its retry
		// advice safe to report. An uncertain transfer below is different.
		v.diagnostics.AddError("The cluster still has its previous receipt", "A receipt update was sent. A fresh read confirmed the previous receipt. No new state row was recorded. Verify ownership before retrying.")
		return
	}
	// A missing answer can mean that the transfer succeeded. Keep the
	// candidate UID and new receipt, never the prior owner's authority.
	v.clear = false
	v.state = ""
	v.failedRead = a.kind == clusterUnreadable || a.kind == clusterSame && keepableState(stateString(a.cluster.State))
	v.diagnostics = diag.Diagnostics{diag.NewErrorDiagnostic("Could not finish the cluster claim", "A receipt update was sent. State retains the UID and proposed receipt. Check the live receipt and access settings before retrying.")}
	pinCreate(ctx, resp.Private, h.uid, o.token, o.receipt, &resp.Diagnostics)
	recordClusterOwnership(ctx, &resp.State, resp.Private, o.receipt, &resp.Diagnostics)
	resp.Diagnostics.Append(unsettledCreateKey.set(ctx, resp.Private, true)...)
}
