package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	listschema "github.com/hashicorp/terraform-plugin-framework/list/schema"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

func networkListSpec() listSpec {
	return listSpec{
		suffix:      networkResourceSuffix,
		newResource: newNetworkResource,
		description: "Every network in a project that a tenant made. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			nameIncludePlatformOwned: listPlatformOwnedAttribute("networks", nameClusterID),
		}),
		find: listScopedOwnedRows(listNetworks, func(view catalogNetwork, owned bool, diags *diag.Diagnostics) listRow {
			if view.Err != nil {
				diags.AddWarning("A network in this project was left out", redactDiagnosticText(networkCatalogError(view.Err).Error()))
				return listRow{}
			}
			return listRow{id: view.ID, display: view.DisplayName, state: view.State,
				excluded: view.ClusterID != nil && !owned}
		}),
	}
}

func subnetListSpec() listSpec {
	return listSpec{
		suffix:      subnetResourceSuffix,
		newResource: newSubnetResource,
		description: "Every subnet a tenant made, on one network or on every network in a project. " +
			goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			nameNetwork: listschema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Network to search. Left out, every network in the project is searched.",
				Validators:          idValidators(),
			},
			nameIncludePlatformOwned: listPlatformOwnedAttribute("subnets", nameClusterID),
		}),
		find: func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
			target, scoped := listScope(meta, config, diags)
			owned := config.flag(nameIncludePlatformOwned, diags)
			networkID, named := known(config.str(nameNetwork, diags))
			if !scoped || diags.HasError() {
				return nil
			}
			return listChildren(listParent{target: target, name: networkID, named: named, key: nameNetwork, noun: nameNetwork}, diags,
				func() ([]string, bool) { return subnetNetworkIDs(ctx, meta, target, diags) },
				func(parent string, d *diag.Diagnostics) ([]network.Subnet, bool) {
					return listSubnets(ctx, meta, target, parent, d)
				},
				func(s network.Subnet) listRow {
					return listRow{id: deref(s.Id), display: s.DisplayName, state: stateString(s.State),
						excluded: s.ClusterId != nil && !owned}
				})
		},
	}
}

func subnetNetworkIDs(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]string, bool) {
	rows, ok := listNetworks(ctx, meta, target, diags)
	if !ok {
		return nil, false
	}
	var ids []string
	for _, view := range rows {
		if view.Err == nil && view.ID != "" && !goingAway(view.State) {
			ids = append(ids, view.ID)
		}
	}
	return ids, true
}

func securityGroupListSpec() listSpec {
	return listSpec{
		suffix:      securityGroupResourceSuffix,
		newResource: newSecurityGroupResource,
		description: "Every security group in a project that a tenant made. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			nameIncludePlatformOwned: listPlatformOwnedAttribute("security groups, each VPC's default,", nameOwnerKind),
		}),
		find: listScopedOwnedRows(listSecurityGroupsForAdoption, func(g securitygroup.Group, owned bool, _ *diag.Diagnostics) listRow {
			return listRow{id: g.Id, display: g.DisplayName, state: stateString(g.State),
				excluded: !g.IsTenantOwned() && !owned}
		}),
	}
}

func listSecurityGroupsForAdoption(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]securitygroup.Group, bool) {
	return listSecurityGroups(ctx, meta, target, k0rdent.ListSecurityGroupsParams{}, diags)
}

func peeringVPCIDs(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]string, bool) {
	ids, stable, err := vpcCatalog(meta, target).BindingIDs(ctx, vpcCatalogLimits())
	return reportOffsetCatalog(diags, "VPCs", ids, stable, err)
}

func vpcPeeringListSpec() listSpec {
	return listSpec{
		suffix:      vpcPeeringResourceSuffix,
		newResource: vpcPeeringResourceWith(nil),
		description: "Every peering on one VPC, or on every VPC in a project. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			"vpc": listschema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "VPC to search. Left out, every VPC in the project is searched.",
				Validators:          idValidators(),
			},
		}),
		find: func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
			target, scoped := listScope(meta, config, diags)
			vpc, named := known(config.str("vpc", diags))
			if !scoped || diags.HasError() {
				return nil
			}
			return listChildren(listParent{target: target, name: vpc, named: named, key: "vpc", noun: "VPC"}, diags,
				func() ([]string, bool) { return peeringVPCIDs(ctx, meta, target, diags) },
				func(parent string, d *diag.Diagnostics) ([]k0rdent.VPCPeering, bool) {
					return listVPCPeerings(ctx, meta, target, parent, d)
				},
				func(p k0rdent.VPCPeering) listRow {
					return listRow{id: deref(p.Id), display: p.DisplayName, state: stateString(p.State)}
				})
		},
	}
}

func vpcSecurityGroupsListSpec() listSpec {
	return listSpec{
		suffix:      vpcSecurityGroupsResourceSuffix,
		newResource: newVPCSecurityGroupsResource,
		description: "The security group binding of every VPC in a project. Every VPC has one, so this " +
			"finds one per VPC. On a `nico` VPC it holds the VPC's default group until something " +
			"else is bound, and on any other backend it's empty. " + goingAwayNote,
		attributes: scopedAttributes(nil),
		find: func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
			target, ok := listScope(meta, config, diags)
			if !ok {
				return nil
			}
			rows, ok := listVPCBindings(ctx, meta, target, diags)
			if !ok {
				return nil
			}
			out := make([]listedObject, 0, len(rows))
			for _, v := range rows {
				out = append(out, listedObject{scopedIdentity(target, "vpc", v.VPC), displayName(v.DisplayName, v.VPC)})
			}
			return out
		},
	}
}
