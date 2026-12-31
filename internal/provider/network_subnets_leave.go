package provider

import (
	"context"
	"slices"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

// subnetsLeave reports whether every subnet of a network is being deleted, by
// the platform or by this run. Terraform deletes the two side by side after a
// stopped replacement or when the subnet names a literal network ID. Give
// parallel deletes time to start without resending the refused network delete.
// Once no subnet is left, ask for one more try: the refusal may predate the list.
func subnetsLeave(meta *Meta, target clusterTarget, networkID string) func(context.Context) bool {
	lastTry := false
	var start time.Time
	return func(ctx context.Context) bool {
		if lastTry {
			return false
		}
		if start.IsZero() {
			start = time.Now()
		}
		empty, leaving := waitForLeavingSubnets(ctx, meta, target, networkID, start)
		lastTry = empty
		return leaving
	}
}

func waitForLeavingSubnets(ctx context.Context, meta *Meta, target clusterTarget, networkID string, start time.Time) (empty, leaving bool) {
	stays := func(subnet network.Subnet) bool {
		return stateString(subnet.State) != string(k0rdent.SubnetStateDeleting) && !meta.takeovers.deletes(uidOf(subnet.Uid))
	}
	for {
		var unread diag.Diagnostics
		subnets, ok := listSubnets(ctx, meta, target, networkID, &unread)
		if !ok || unread.HasError() {
			return false, false
		}
		if !slices.ContainsFunc(subnets, stays) {
			return len(subnets) == 0, true
		}
		left := meta.Wait.ReferenceWindow - time.Since(start)
		if left <= 0 || sleepOrCancel(ctx, min(left, meta.Wait.ReferenceWindow/10)) != nil {
			return false, false
		}
	}
}
