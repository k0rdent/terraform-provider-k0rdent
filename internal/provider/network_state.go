package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

func networkStateFrom(ctx context.Context, n network.Network, prior networkModel, defaults defaultTags) (networkModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	view, err := knownNetwork(n)
	if err != nil {
		diags.AddError("The network could not be read", redactDiagnosticText(err.Error()))
		return networkModel{}, diags
	}
	md, d := prior.metadata().readTagged(view.DisplayName, view.Description, tagAnswerOf(view.Tags), defaults)
	diags.Append(d...)

	out := networkModel{

		ID:                  types.StringValue(view.ID),
		CreateToken:         types.StringNull(),
		Region:              prior.Region,
		Project:             prior.Project,
		Timeouts:            prior.Timeouts,
		OnCreateTimeout:     prior.OnCreateTimeout,
		DisplayName:         md.DisplayName,
		Description:         md.Description,
		Tags:                md.Tags,
		TagsAll:             md.TagsAll,
		SelfLink:            stringOrNull(view.SelfLink),
		UID:                 uidValue(view.UID),
		CreateReceiptDigest: knownOrNull(prior.CreateReceiptDigest),
		CreateTokenDigest:   knownOrNull(prior.CreateTokenDigest),
		createToken:         createTokenOf(view.Tags),
		receipt:             ownershipReceipt(view.Tags),
		VPC:                 stringOrNull(view.VPC),
		ClusterID:           stringOrNull(view.ClusterID),
		Type:                types.StringValue(view.Type),
		State:               textOrNull(&view.State),
	}

	evpn, isEVPN := view.AsEVPN()
	ib, isInfiniBand := view.AsInfiniBand()
	nvlink, isNVLink := view.AsNVLink()
	switch {
	case isEVPN:
		e := &networkEVPNModel{
			ServiceType:    types.StringValue(string(evpn.Evpn.Type)),
			MTU:            int64OrNull(evpn.Mtu),
			DHCPEnabled:    boolOrFalse(evpn.DhcpEnabled),
			VlanIDResolved: types.StringNull(),
		}
		if evpn.Vlan != nil {
			e.VlanIDResolved = stringOrNull(evpn.Vlan.Id)
		}
		e.VlanID = e.VlanIDResolved
		if prior.EVPN != nil {
			e.VlanID = keepConfigured(prior.EVPN.VlanID, e.VlanIDResolved.ValueStringPointer())
		}
		servers, d := networkDNSState(ctx, evpn.DnsServers, prior.EVPN)
		diags.Append(d...)
		e.DNSServers = servers
		out.EVPN = e

	case isInfiniBand:
		i := &networkIBModel{
			Partition:     stringOrNull(ib.Infiniband.Partition),
			PkeyAllocated: stringOrNull(ib.Infiniband.Pkey),
			Index0:        boolOrFalse(ib.Infiniband.Index0),
			// Null when absent: the fabric's default for an unset value is on.
			IPOverIB: boolOrNull(ib.Infiniband.IpOverIb),
		}
		// The nico backend answers the partition's own PKey whatever was asked, so the configured one is kept.
		i.Pkey = types.StringNull()
		if prior.InfiniBand != nil {
			i.Pkey = prior.InfiniBand.Pkey
			if i.Pkey.IsUnknown() {
				i.Pkey = i.PkeyAllocated
			}
		}
		out.InfiniBand = i

	case isNVLink:
		nv := &networkNVLinkModel{Partition: types.StringNull()}
		if nvlink.Nvlink != nil {
			nv.Partition = stringOrNull(nvlink.Nvlink.Partition)
		}
		out.NVLink = nv
	}

	return out, diags
}

func networkDNSState(ctx context.Context, reported *[]string, prior *networkEVPNModel) (types.List, diag.Diagnostics) {
	if reported == nil && prior != nil && !leftOut(prior.DNSServers) && len(prior.DNSServers.Elements()) == 0 {
		return prior.DNSServers, nil
	}
	return stringListOrNull(ctx, reported)
}

func (r *networkResource) readNetwork(ctx context.Context, read stateRead[network.Network], prior networkModel) (networkModel, bool, diag.Diagnostics) {
	got, diags := readObject(ctx, nameNetwork, read)
	if got == nil {
		return networkModel{}, false, diags
	}
	out, d := r.projectNetwork(ctx, *got, prior)
	diags.Append(d...)
	return out, true, diags
}

func (r *networkResource) projectNetwork(ctx context.Context, got network.Network, prior networkModel) (networkModel, diag.Diagnostics) {
	out, diags := networkStateFrom(ctx, got, prior, r.meta.defaultTags())
	out.settlement = observedSettlement(networkStates, networkView{Network: got})
	return out, diags
}
