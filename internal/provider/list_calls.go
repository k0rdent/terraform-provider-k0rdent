package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	noSuchNetwork        = "No such network"
	noSuchVPC            = "No such VPC"
	noSuchScope          = "No such scope"
	noSuchServiceAccount = "No such service account"
)

func listSubnets(ctx context.Context, meta *Meta, target clusterTarget, network string, diags *diag.Diagnostics) ([]k0rdent.Subnet, bool) {
	return listByOffset(diags, "subnets", func(s k0rdent.Subnet) string { return deref(s.Id) },
		func(offset, limit int32) (page[k0rdent.Subnet], error) {
			got, err := meta.Client.ListSubnetsWithResponse(ctx, target.region, target.project, network,
				&k0rdent.ListSubnetsParams{Offset: &offset, Limit: &limit})
			if err != nil {
				return page[k0rdent.Subnet]{}, err
			}
			if isNotFound(got.HTTPResponse, got.Body) {
				return page[k0rdent.Subnet]{}, refusePage(noSuchNetwork,
					fmt.Sprintf("No network named %q in project %q of region %q.", network, target.project, target.region))
			}
			if got.JSON200 == nil {
				return page[k0rdent.Subnet]{}, unreadPage(got.HTTPResponse, got.Body)
			}
			return page[k0rdent.Subnet]{items: got.JSON200.Subnets, total: got.JSON200.TotalCount}, nil
		})
}

func listSecurityGroups(ctx context.Context, meta *Meta, target clusterTarget, params k0rdent.ListSecurityGroupsParams, diags *diag.Diagnostics) ([]k0rdent.SecurityGroup, bool) {
	return listByOffset(diags, "security groups", func(g k0rdent.SecurityGroup) string { return g.Id },
		func(offset, limit int32) (page[k0rdent.SecurityGroup], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := meta.Client.ListSecurityGroupsWithResponse(ctx, target.region, target.project, &params)
			return listPageFromResponse(got, err, func(payload *k0rdent.SecurityGroupPage) page[k0rdent.SecurityGroup] {
				return page[k0rdent.SecurityGroup]{items: payload.SecurityGroups, total: payload.TotalCount}
			})
		})
}

func listVPCs(ctx context.Context, meta *Meta, target clusterTarget, params k0rdent.ListVPCsParams, diags *diag.Diagnostics) ([]k0rdent.VPC, bool) {
	return listByOffset(diags, "VPCs", func(v k0rdent.VPC) string { return v.Id }, func(offset, limit int32) (page[k0rdent.VPC], error) {
		params.Offset, params.Limit = &offset, &limit
		got, err := meta.Client.ListVPCsWithResponse(ctx, target.region, target.project, &params)
		return listPageFromResponse(got, err, func(payload *k0rdent.VPCPage) page[k0rdent.VPC] {
			return page[k0rdent.VPC]{items: payload.Vpcs, total: payload.TotalCount}
		})
	})
}

func listAddressPools(ctx context.Context, meta *Meta, region string, diags *diag.Diagnostics) ([]k0rdent.AddressPool, bool) {
	return listByOffset(diags, "address pools", func(p k0rdent.AddressPool) string { return deref(p.Id) },
		func(offset, limit int32) (page[k0rdent.AddressPool], error) {
			got, err := meta.Client.ListAddressPoolsWithResponse(ctx, region, &k0rdent.ListAddressPoolsParams{Offset: &offset, Limit: &limit})
			return listPageFromResponse(got, err, func(payload *k0rdent.AddressPoolPage) page[k0rdent.AddressPool] {
				return page[k0rdent.AddressPool]{items: payload.AddressPools, total: payload.TotalCount}
			})
		})
}

func listVPCPeerings(ctx context.Context, meta *Meta, target clusterTarget, vpc string, diags *diag.Diagnostics) ([]k0rdent.VPCPeering, bool) {
	rows, err := readVPCPeerings(ctx, meta, target, vpc)
	var resp pageResponse
	switch {
	case errors.As(err, &resp) && isNotFound(resp.resp, resp.body):
		diags.AddError(noSuchVPC,
			fmt.Sprintf("No VPC named %q in project %q of region %q.", vpc, target.project, target.region))
		return nil, false
	case err != nil:
		addListError(diags, "VPC peerings", err)
		return nil, false
	}
	return rows, true
}

func readVPCPeerings(ctx context.Context, meta *Meta, target clusterTarget, vpc string) ([]k0rdent.VPCPeering, error) {
	return byToken(catalog, "VPC peerings", func(token *string, size *int) (page[k0rdent.VPCPeering], error) {
		got, err := meta.Client.ListVPCPeeringsWithResponse(ctx, target.region, target.project, vpc,
			&k0rdent.ListVPCPeeringsParams{PageToken: token, PageSize: size})
		return listPageFromResponse(got, err, func(payload *k0rdent.VPCPeeringPage) page[k0rdent.VPCPeering] {
			return page[k0rdent.VPCPeering]{items: payload.Peerings, next: payload.NextPageToken}
		})
	})
}

func listClusters(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.Cluster, bool) {
	return listByToken(diags, "clusters", func(token *string, size *int) (page[k0rdent.Cluster], error) {
		got, err := meta.Client.ListClustersWithResponse(ctx, target.region, target.project,
			&k0rdent.ListClustersParams{PageToken: token, PageSize: size})
		return listPageFromResponse(got, err, func(payload *k0rdent.ClusterPage) page[k0rdent.Cluster] {
			return page[k0rdent.Cluster]{items: payload.Clusters, next: payload.NextPageToken}
		})
	})
}

func listInstanceGroups(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.InstanceGroup, bool) {
	return listByToken(diags, "instance groups", func(token *string, size *int) (page[k0rdent.InstanceGroup], error) {
		got, err := meta.Client.ListInstanceGroupsWithResponse(ctx, target.region, target.project,
			&k0rdent.ListInstanceGroupsParams{PageToken: token, PageSize: size})
		return listPageFromResponse(got, err, func(payload *k0rdent.InstanceGroupPage) page[k0rdent.InstanceGroup] {
			return page[k0rdent.InstanceGroup]{items: payload.InstanceGroups, next: payload.NextPageToken}
		})
	})
}

func listFileStores(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.FileStore, bool) {
	return listByToken(diags, "file stores", func(token *string, size *int) (page[k0rdent.FileStore], error) {
		got, err := meta.Client.ListFileStoresWithResponse(ctx, target.region, target.project,
			&k0rdent.ListFileStoresParams{PageToken: token, PageSize: size})
		return listPageFromResponse(got, err, func(payload *k0rdent.FileStorePage) page[k0rdent.FileStore] {
			return page[k0rdent.FileStore]{items: rowsOf(payload.FileStores), next: payload.NextPageToken}
		})
	})
}

func listServiceAccounts(ctx context.Context, meta *Meta, org string, scope k0rdent.ListServiceAccountsParamsScope, scopeID string, diags *diag.Diagnostics) ([]k0rdent.ServiceAccount, bool) {
	params := k0rdent.ListServiceAccountsParams{Scope: scope, ScopeId: scopeID}
	return listByOffset(diags, "service accounts", func(sa k0rdent.ServiceAccount) string { return sa.Id },
		func(offset, limit int32) (page[k0rdent.ServiceAccount], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := meta.Client.ListServiceAccountsWithResponse(ctx, org, &params)
			if err != nil {
				return page[k0rdent.ServiceAccount]{}, err
			}
			if isNotFound(got.HTTPResponse, got.Body) {
				return page[k0rdent.ServiceAccount]{}, refusePage(noSuchScope,
					fmt.Sprintf("No %s %q in organization %q to list service accounts at.", scope, scopeID, org))
			}
			if got.JSON200 == nil {
				return page[k0rdent.ServiceAccount]{}, unreadPage(got.HTTPResponse, got.Body)
			}
			return page[k0rdent.ServiceAccount]{items: got.JSON200.ServiceAccounts, total: got.JSON200.TotalCount}, nil
		})
}

func listServiceAccountCredentials(ctx context.Context, meta *Meta, org, account string, diags *diag.Diagnostics) ([]k0rdent.ServiceAccountCredential, bool) {
	var params k0rdent.ListServiceAccountCredentialsParams
	return listByOffset(diags, "credentials", func(c k0rdent.ServiceAccountCredential) string { return deref(c.Id) },
		func(offset, limit int32) (page[k0rdent.ServiceAccountCredential], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := meta.Client.ListServiceAccountCredentialsWithResponse(ctx, org, account, &params)
			if err != nil {
				return page[k0rdent.ServiceAccountCredential]{}, err
			}
			if isNotFound(got.HTTPResponse, got.Body) {
				return page[k0rdent.ServiceAccountCredential]{}, refusePage(noSuchServiceAccount,
					fmt.Sprintf("No service account %q in organization %q.", account, org))
			}
			if got.JSON200 == nil {
				return page[k0rdent.ServiceAccountCredential]{}, unreadPage(got.HTTPResponse, got.Body)
			}
			return page[k0rdent.ServiceAccountCredential]{items: got.JSON200.Credentials, total: got.JSON200.TotalCount}, nil
		})
}

func underEach(parents []string, noun string, walked bool, diags *diag.Diagnostics, each func(parent string, d *diag.Diagnostics) bool) bool {
	for _, parent := range parents {
		var d diag.Diagnostics
		ok := each(parent, &d)
		switch {
		case ok:
			diags.Append(d...)
		case walked && parentGone(d):
			diags.AddWarning(fmt.Sprintf("The %s %q went away during the search", noun, parent),
				fmt.Sprintf("It was listed, then answered 404 to the list under it, so nothing under %s %q is in "+
					"the results.", noun, parent))
		default:
			diags.Append(d...)
			return false
		}
	}
	return true
}

func parentGone(d diag.Diagnostics) bool {
	errs := d.Errors()
	if len(errs) == 0 {
		return false
	}
	for _, e := range errs {
		switch e.Summary() {
		case noSuchNetwork, noSuchVPC, noSuchScope, noSuchServiceAccount:
		default:
			return false
		}
	}
	return true
}
