package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func (r *networkResource) finishNetworkClaim(ctx context.Context, target clusterTarget, made createdAs, key createKey, plan networkModel) (networkModel, diag.Diagnostics) {
	get := r.claimedNetwork(target, made, key)
	poll := networkReader(get)
	prior, _, ds := r.readNetwork(ctx, get, plan)
	if ds.HasError() {
		warnClaimRetry(&ds)
		return networkModel{}, ds
	}
	refuseDifferentSettings(&ds, nameNetwork, networkFixedSettings(plan, prior)...)
	plan.TagsAll = r.meta.claimTagsAll(ctx, plan.metadata(), prior.metadata(), &ds)
	if ds.HasError() {
		return networkModel{}, ds
	}
	next, updates := r.reconcileNetworkClaim(ctx, target, plan, prior, get, poll)
	ds.Append(updates...)
	return next, ds
}

func (r *networkResource) claimedNetwork(target clusterTarget, made createdAs, key createKey) stateRead[network.Network] {
	return claimedCreateReader(r.getNetwork(target, made.id), key, made, func(got *network.Network) (string, string, string) {
		view := networkIdentity(got)
		return view.ID, uidOf(view.UID), view.createProof(key, made.id)
	})
}

// networkFixedSettings compares the fabric type and the configured settings.
// Recovery records the live values of settings the configuration omits.
func networkFixedSettings(want, have networkModel) []fixedSetting {
	switch {
	case want.EVPN != nil && have.EVPN != nil:
		w, h, at := *want.EVPN, *have.EVPN, path.Root(nameEVPNFabric)
		return []fixedSetting{
			{at.AtName("service_type"), knownFabricValueMatches(w.ServiceType, h.ServiceType)},
			{at.AtName("mtu"), knownFabricValueMatches(w.MTU, h.MTU)},
			{at.AtName("dhcp_enabled"), knownFabricValueMatches(w.DHCPEnabled, h.DHCPEnabled)},
			{at.AtName("dns_servers"), knownFabricValueMatches(w.DNSServers, h.DNSServers)},
			{at.AtName("vlan_id"), evpnVLANMatches(w, h)},
		}
	case want.InfiniBand != nil && have.InfiniBand != nil:
		w, h, at := *want.InfiniBand, *have.InfiniBand, path.Root(nameInfiniBandFabric)
		return []fixedSetting{
			{at.AtName(namePartition), knownFabricValueMatches(w.Partition, h.Partition)},
			{at.AtName("pkey"), knownFabricValueMatches(w.Pkey, h.PkeyAllocated)},
			{at.AtName("index0"), knownFabricValueMatches(w.Index0, h.Index0)},
			{at.AtName("ip_over_ib"), knownFabricValueMatches(w.IPOverIB, h.IPOverIB)},
		}
	case want.NVLink != nil && have.NVLink != nil:
		return []fixedSetting{{path.Root(nameNVLinkFabric).AtName(namePartition),
			knownFabricValueMatches(want.NVLink.Partition, have.NVLink.Partition)}}
	default:
		return []fixedSetting{{path.Root("type"), false}}
	}
}

func platformVLAN(v types.String) bool { return leftOut(v) || v.ValueString() == "auto" }

func knownFabricValueMatches(want, have attr.Value) bool {
	return leftOut(want) || want.Equal(have)
}

func (r *networkResource) reconcileNetworkClaim(ctx context.Context, target clusterTarget, plan, prior networkModel,
	get stateRead[network.Network], poll stateRead[networkView]) (networkModel, diag.Diagnostics) {
	md, changed, ds := plan.metadata().takeover(ctx, prior.metadata())
	if ds.HasError() || !changed {
		return prior, ds
	}
	ctx, cancel := withTimeout(ctx, plan.Timeouts.Update, r.meta.Wait.Timeout, &ds)
	defer cancel()
	if ds.HasError() {
		return networkModel{}, ds
	}
	ctx = confirmBeforeResend(ctx, requireClaimedRead(get))
	updated, _ := r.patchNetworkMetadata(ctx, target, networkOwnership{prior: prior, held: true, observed: prior}, md, &ds)
	if updated == nil {
		warnClaimRetry(&ds)
		return networkModel{}, ds
	}
	// Claim reconciliation always requires a settled network.
	if !networkMetadataKeptFailure(prior, updated) {
		if err := r.waitForNetwork(ctx, networkSettling, poll); err != nil {
			addWaitError(&ds, networkSettleChange, err)
			warnClaimRetry(&ds)
			return networkModel{}, ds
		}
	}
	next, finalDiags := r.readNetworkClaimUpdate(ctx, plan, prior.State, get, poll)
	ds.Append(finalDiags...)
	if ds.HasError() {
		warnClaimRetry(&ds)
	}
	return next, ds
}

func (r *networkResource) readNetworkClaimUpdate(ctx context.Context, plan networkModel, active types.String,
	get stateRead[network.Network], poll stateRead[networkView]) (networkModel, diag.Diagnostics) {
	next, _, ds, err := settledRead(ctx, active, networkStates.settle,
		func(ctx context.Context) (networkModel, types.String, bool, diag.Diagnostics) {
			m, found, ds := r.readNetwork(ctx, get, plan)
			return m, m.State, found, ds
		},
		func(ctx context.Context) error { return r.waitForNetwork(ctx, networkSettling, poll) })
	if err != nil {
		addWaitError(&ds, networkSettleChange, err)
	}
	if ds.HasError() {
		return next, ds
	}
	ds.Append(networkClaimDiffers(ctx, plan, next)...)
	return next, ds
}

func networkClaimDiffers(ctx context.Context, plan, have networkModel) diag.Diagnostics {
	_, differs, ds := plan.metadata().takeover(ctx, have.metadata())
	if differs {
		ds.AddError("The claimed network did not reach the planned settings", "The platform still reports different metadata after the update.")
	}
	return ds
}

func networkIdentity(observed *network.Network) networkView {
	view, err := knownNetwork(*observed)
	if err != nil {
		return networkView{}
	}
	return view
}

func (v networkView) createProof(key createKey, id string) string {
	if key.durableToken && (v.ID != id || stateString(v.ClusterID) != "") {
		return ""
	}
	return createTokenOf(v.Tags)
}

func evpnVLANMatches(want, have networkEVPNModel) bool {
	return platformVLAN(want.VlanID) || want.VlanID.Equal(have.VlanIDResolved)
}
