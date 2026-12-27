package provider

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func (r *networkResource) finishNetworkClaim(ctx context.Context, target clusterTarget, made createdAs, key createKey, plan networkModel) (networkModel, diag.Diagnostics) {
	get := r.claimedNetwork(target, made, key)
	poll := networkReader(get)
	var ds diag.Diagnostics
	if err := r.waitForNetwork(ctx, networkProvisioning, poll); err != nil {
		addClaimProvisionError(&ds, nameNetwork, ResourceName(networkResourceSuffix), scopedImportID(target)(made.id),
			"The claimed network did not finish provisioning", err)
		return networkModel{}, ds
	}
	prior, _, ds := r.readNetwork(ctx, get, plan)
	if ds.HasError() {
		warnClaimRetry(&ds)
		return networkModel{}, ds
	}
	fabric := checkClaimFabric(plan, prior)
	if fabric.changed != "" {
		refuseClaimInput(&ds, nameNetwork, fabric.changed, "The requested network fabric differs from the platform's, or the platform could not verify its settings.")
		return networkModel{}, ds
	}
	claimed := claimedObject{nameNetwork, ResourceName(networkResourceSuffix), made.id, scopedImportID(target)(made.id)}
	if fabric.unasked != "" {
		claimed.refuseUnasked(&ds, fabric.at, fabric.unasked)
		return networkModel{}, ds
	}
	next, updates := r.reconcileNetworkClaim(ctx, target, plan, prior, get, poll)
	ds.Append(updates...)
	if !ds.HasError() {
		claimed.warnPlatformChosen(&ds, fabric.chosen)
	}
	return next, ds
}

func (r *networkResource) claimedNetwork(target clusterTarget, made createdAs, key createKey) stateRead[network.Network] {
	return claimedCreateReader(r.getNetwork(target, made.id), key, made, func(got *network.Network) (string, string, string) {
		view := networkIdentity(got)
		return view.ID, uidOf(view.UID), view.createProof(key, made.id)
	})
}

// claimFabric records mismatches and reported values for settings the platform can choose.
type claimFabric struct {
	// changed names a configured setting that reads back different.
	changed string
	// unasked says why the network carries a setting this create wouldn't
	// have made, and at names it.
	unasked string
	at      path.Path
	chosen  []string
}

func checkClaimFabric(want, have networkModel) claimFabric {
	var c claimFabric
	switch {
	case want.EVPN != nil && have.EVPN != nil:
		c.checkEVPN(*want.EVPN, *have.EVPN)
	case want.InfiniBand != nil && have.InfiniBand != nil:
		c.checkInfiniBand(*want.InfiniBand, *have.InfiniBand)
	case want.NVLink != nil && have.NVLink != nil:
		w, h := want.NVLink.Partition, have.NVLink.Partition
		switch {
		case !knownFabricValueMatches(w, h):
			c.changed = nameNVLinkFabric
		case leftOut(w) && !h.IsNull():
			c.unasked = fmt.Sprintf("it is bound to NVLink partition %s, and this configuration leaves `%s` out, "+
				"which the API reports as no partition", h, namePartition)
			c.at = path.Root(nameNVLinkFabric).AtName(namePartition)
		}
	default:
		c.changed = "type"
	}
	return c
}

func (c *claimFabric) checkEVPN(want, have networkEVPNModel) {
	settingsMatch := knownFabricValueMatches(want.ServiceType, have.ServiceType) && knownFabricValueMatches(want.MTU, have.MTU) &&
		knownFabricValueMatches(want.DHCPEnabled, have.DHCPEnabled) && knownFabricValueMatches(want.DNSServers, have.DNSServers)
	if !settingsMatch || !evpnVLANMatches(want, have) {
		c.changed = nameEVPNFabric
		return
	}
	switch {
	case leftOut(want.DNSServers) && len(have.DNSServers.Elements()) > 0:
		c.refuseOmitted(nameEVPNFabric, "dns_servers", have.DNSServers)
		return
	case leftOut(want.MTU) && !leftOut(have.MTU):
		c.refuseOmitted(nameEVPNFabric, "mtu", have.MTU)
		return
	}
	// The API reports "auto" as configured, so only a pinned id says anything.
	if platformVLAN(want.VlanID) && have.VlanIDResolved.ValueString() != "auto" {
		c.choose(nameEVPNFabric, "vlan_id_resolved", types.StringNull(), have.VlanIDResolved)
	}
}

func (c *claimFabric) checkInfiniBand(want, have networkIBModel) {
	if !knownFabricValueMatches(want.Partition, have.Partition) || !knownFabricValueMatches(want.Index0, have.Index0) ||
		!knownFabricValueMatches(want.IPOverIB, have.IPOverIB) {
		c.changed = nameInfiniBandFabric
		return
	}
	switch {
	case leftOut(want.Partition) && !leftOut(have.Partition):
		c.refuseOmitted(nameInfiniBandFabric, namePartition, have.Partition)
		return
	case leftOut(want.Pkey) && !leftOut(have.PkeyAllocated):
		c.refuseOmitted(nameInfiniBandFabric, "pkey", have.PkeyAllocated)
		return
	case !leftOut(want.Pkey) && !want.Pkey.Equal(have.PkeyAllocated):
		c.unasked = fmt.Sprintf("its PKey reads back as %s and the configuration specifies %s", shownFabricValue(have.PkeyAllocated), want.Pkey)
		c.at = path.Root(nameInfiniBandFabric).AtName("pkey")
		return
	}
	// State reads an absent index0 as false, so only true says anything.
	if have.Index0.ValueBool() {
		c.choose(nameInfiniBandFabric, "index0", want.Index0, have.Index0)
	}
	c.choose(nameInfiniBandFabric, "ip_over_ib", want.IPOverIB, have.IPOverIB)
}

func (c *claimFabric) choose(fabric, name string, want, have attr.Value) {
	if leftOut(want) && !leftOut(have) {
		c.chosen = append(c.chosen, fabric+"."+name+" = "+have.String())
	}
}

func platformVLAN(v types.String) bool { return leftOut(v) || v.ValueString() == "auto" }

func shownFabricValue(v attr.Value) string {
	if leftOut(v) {
		return "none"
	}
	return v.String()
}

func (c *claimFabric) refuseOmitted(fabric, name string, reported attr.Value) {
	c.unasked = fmt.Sprintf("it reports `%s.%s` as %s and this configuration omits that setting", fabric, name, reported)
	c.at = path.Root(fabric).AtName(name)
}

func knownFabricValueMatches(want, have attr.Value) bool {
	return leftOut(want) || want.Equal(have)
}

func (r *networkResource) reconcileNetworkClaim(ctx context.Context, target clusterTarget, plan, prior networkModel,
	get stateRead[network.Network], poll stateRead[networkView]) (networkModel, diag.Diagnostics) {
	md, changed, ds := plan.metadata().patch(ctx, prior.metadata())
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
	_, differs, d := plan.metadata().patch(ctx, next.metadata())
	ds.Append(d...)
	if differs {
		ds.AddError("The claimed network did not reach the planned settings", "The platform still reports different metadata after the update.")
	}
	return next, ds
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
