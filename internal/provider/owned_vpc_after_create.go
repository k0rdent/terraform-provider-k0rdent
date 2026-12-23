package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func ownedVPCAfterCreate(ctx context.Context, lookup ownedVPCLookup) (types.String, diag.Diagnostics) {
	out, diags := ownedVPC(ctx, lookup.meta, lookup.target, lookup.kind, lookup.uid)
	return ownedVPCAfterCreateObserved(ctx, lookup, out, diags)
}

// ownedVPCLookup is what the lookup of a new owner's VPC searches for: the
// owner's kind, ID and UID in its scope. The VPC found is passed separately.
type ownedVPCLookup struct {
	meta               *Meta
	target             clusterTarget
	ownerKind, ownerID string
	kind               k0rdent.VPCOwnerKind
	uid                string
}

func ownedVPCAfterCreateObserved(ctx context.Context, lookup ownedVPCLookup, out types.String, first diag.Diagnostics) (types.String, diag.Diagnostics) {
	out, diags, _ := ownedVPCAfterCreateObservedCount(ctx, lookup, out, first)
	return out, diags
}

func ownedVPCAfterCreateObservedCount(ctx context.Context, lookup ownedVPCLookup, out types.String, first diag.Diagnostics) (types.String, diag.Diagnostics, int) {
	meta, target := lookup.meta, lookup.target
	ownerKind, ownerID, kind, uid := lookup.ownerKind, lookup.ownerID, lookup.kind, lookup.uid
	window := meta.Wait.OwnedVPCWindow
	if window <= 0 {
		if ctx.Err() != nil {
			return out, first, 0
		}
		return out, first, 1
	}
	window = min(window, DefaultOwnedVPCWindow)
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()

	interval := meta.Wait.OwnedVPCInterval
	if interval <= 0 {
		interval = DefaultOwnedVPCInterval
	}
	interval = min(interval, DefaultOwnedVPCMaxInterval)

	var diags, lastListError diag.Diagnostics
	firstScan := true
	lookups := 0
	for {
		d := first
		if !firstScan {
			out, d = ownedVPC(ctx, meta, target, kind, uid)
		}
		if ctx.Err() != nil {
			break
		}
		lookups++
		firstScan = false
		if observeOwnedVPCList(ctx, &diags, &lastListError, d, out) {
			return out, diags, lookups
		}
		if sleepOrCancel(ctx, interval) != nil {
			break
		}
		interval = min(interval*2, DefaultOwnedVPCMaxInterval)
	}

	addOwnedVPCAfterCreateWarning(&diags, ownerKind, ownerID, errors.Is(context.Cause(ctx), context.Canceled), lastListError)
	return types.StringNull(), diags, lookups
}

func observeOwnedVPCList(ctx context.Context, diags, lastListError *diag.Diagnostics, d diag.Diagnostics, out types.String) bool {
	diags.Append(d.Warnings()...)
	if d.HasError() {
		*lastListError = d
		for _, e := range d.Errors() {
			if _, unverified := e.(unverifiedListDiagnostic); unverified {
				diags.AddWarning("The list of VPCs changed while it was read", e.Detail())
			}
		}
		return false
	}
	*lastListError = nil
	return ctx.Err() == nil && !out.IsNull()
}

func addOwnedVPCAfterCreateWarning(diags *diag.Diagnostics, ownerKind, ownerID string, interrupted bool, lastListError diag.Diagnostics) {
	detail := fmt.Sprintf("The %s %q settled, but no VPC was listed when the post-create "+
		"wait ended. The %s is ready to use, and state keeps it with `vpc` null. Run apply again once the API lists the VPC: "+
		"it reads the VPC's id and creates anything that uses `vpc`. An empty list leaves it null.", ownerKind, ownerID, ownerKind)
	if interrupted {
		detail = fmt.Sprintf("The %s %q settled, but the post-create wait was interrupted before the VPC was listed. "+
			"The %s is ready to use, and state keeps it with `vpc` null. Run apply again to check for the VPC. Only once the API lists it can Terraform create resources that use `vpc`. An empty list leaves it null.", ownerKind, ownerID, ownerKind)
	}
	for _, e := range lastListError.Errors() {
		detail += "\n\nThe last VPC list failed: " + e.Summary() + "\n\n" + e.Detail()
	}
	diags.AddWarning(fmt.Sprintf("The %s's VPC was not visible after create", ownerKind), detail)
}
