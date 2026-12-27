package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/addresspool"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/iam"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/peering"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
	vpcapi "github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpc"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

const (
	noSuchNetwork        = "No such network"
	noSuchVPC            = "No such VPC"
	noSuchScope          = "No such scope"
	noSuchServiceAccount = "No such service account"
)

type networkScope struct {
	Client network.Client
}

func (m *Meta) networkScope() networkScope {
	return networkScope{Client: network.FromClient(m.Client.ClientInterface, behavior.RetryPolicy{})}
}

func listSubnets(ctx context.Context, meta *Meta, target clusterTarget, networkID string, diags *diag.Diagnostics) ([]network.Subnet, bool) {
	return listByOffset(diags, "subnets", func(s network.Subnet) string { return deref(s.Id) },
		func(offset, limit int32) (page[network.Subnet], error) {
			got, err := meta.networkScope().Client.ListSubnets(ctx, target.region, target.project, networkID,
				&k0rdent.ListSubnetsParams{Offset: &offset, Limit: &limit})
			if response, body := got.HTTPResult(); err == nil && isNotFound(response, body) {
				return page[network.Subnet]{}, refusePage(noSuchNetwork,
					fmt.Sprintf("No network named %q in project %q of region %q.", networkID, target.project, target.region))
			}
			decoded, resp, raw, err := readJSON200(got, err)
			return decodePage(decoded, resp, raw, err, func(payload *network.SubnetPage) page[network.Subnet] {
				return page[network.Subnet]{items: payload.Subnets, total: payload.TotalCount}
			})
		})
}

func securityGroupReader(meta *Meta, target clusterTarget, id string) stateRead[securitygroup.Group] {
	return checkedRead(target, id, func(ctx context.Context) (*securitygroup.Group, *http.Response, []byte, error) {
		return readJSON200(meta.networkScope().Client.GetSecurityGroup(ctx, target.region, target.project, id))
	})
}

func listSecurityGroups(ctx context.Context, meta *Meta, target clusterTarget, params k0rdent.ListSecurityGroupsParams, diags *diag.Diagnostics) ([]securitygroup.Group, bool) {
	read := securitygroup.CatalogReader(func(ctx context.Context, params *k0rdent.ListSecurityGroupsParams) (securitygroup.Page, error) {
		return meta.networkScope().Client.ListSecurityGroups(ctx, target.region, target.project, params)
	})
	p := cappedPager(OffsetPageLimit)
	rows, stable, err := read.All(ctx, params, p.size, p.maxPages, 1+offsetRereads)
	return reportOffsetCatalog(diags, "security groups", rows, stable, err)
}

type vpcScope struct{ Client vpcapi.Operations }

func (m *Meta) vpcScope() vpcScope {
	return vpcScope{Client: vpcapi.Operations{BindingClient: vpcapi.BindingClient{Wire: m.Client.ClientInterface}}}
}

func vpcReader(meta *Meta, target clusterTarget, id string) stateRead[k0rdent.VPC] {
	return sdkHTTPReader(func(ctx context.Context) (*k0rdent.VPC, behavior.Response, error) {
		return meta.vpcScope().Client.GetVPC(ctx, target.region, target.project, id, vpcapi.ReadOptions{})
	})
}

func vpcCatalogLimits() vpcapi.CatalogLimits {
	p := cappedPager(OffsetPageLimit)
	return vpcapi.CatalogLimits{PageSize: p.size, MaxPages: p.maxPages, Attempts: 1 + offsetRereads}
}

func vpcCatalog(meta *Meta, target clusterTarget) vpcapi.CatalogReader {
	return func(ctx context.Context, params *k0rdent.ListVPCsParams) (k0rdent.VPCPage, error) {
		return meta.vpcScope().Client.ListVPCs(ctx, target.region, target.project, params, false)
	}
}

func listVPCs(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.VPC, bool) {
	rows, stable, err := vpcCatalog(meta, target).All(ctx, vpcCatalogLimits())
	return reportOffsetCatalog(diags, "VPCs", rows, stable, err)
}

func listVPCBindings(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]vpcapi.BindingEntry, bool) {
	rows, stable, err := vpcCatalog(meta, target).BindingEntries(ctx, vpcCatalogLimits())
	return reportOffsetCatalog(diags, "VPCs", rows, stable, err)
}

func listAddressPools(ctx context.Context, meta *Meta, region string, diags *diag.Diagnostics) ([]k0rdent.AddressPool, bool) {
	scope := meta.addressPoolScope()
	return listByOffset(diags, "address pools", func(p k0rdent.AddressPool) string { return deref(p.Id) },
		func(offset, limit int32) (page[k0rdent.AddressPool], error) {
			params := &k0rdent.ListAddressPoolsParams{Offset: &offset, Limit: &limit}
			got, err := scope.Client.ListAddressPools(ctx, region, params)
			return page[k0rdent.AddressPool]{items: got.AddressPools, total: got.TotalCount}, err
		})
}

type peeringScope struct{ Client peering.Operations }

func (m *Meta) peeringScope() peeringScope {
	return peeringScope{Client: peering.FromClient(m.Client.ClientInterface, behavior.RetryPolicy{})}
}

func listVPCPeerings(ctx context.Context, meta *Meta, target clusterTarget, vpc string, diags *diag.Diagnostics) ([]k0rdent.VPCPeering, bool) {
	rows, err := readVPCPeerings(ctx, meta, target, vpc)
	if err != nil {
		addPeeringListError(diags, target, vpc, err)
		return nil, false
	}
	return rows, true
}

func peeringParentMissing(err error) bool {
	var resp pageResponse
	return errors.As(err, &resp) && isNotFound(resp.resp, resp.body)
}

func addPeeringListError(diags *diag.Diagnostics, target clusterTarget, vpc string, err error) {
	if peeringParentMissing(err) {
		diags.AddError(noSuchVPC,
			fmt.Sprintf("No VPC named %q in project %q of region %q.", vpc, target.project, target.region))
		return
	}
	addListError(diags, "VPC peerings", err)
}

func readVPCPeerings(ctx context.Context, meta *Meta, target clusterTarget, vpc string) ([]k0rdent.VPCPeering, error) {
	local := vpcref.Reference{Region: target.region, Project: target.project, ID: vpc}
	rows, answer, err := meta.peeringScope().Client.ListVPCPeerings(ctx, local, catalog.size, catalog.maxPages)
	if err == nil {
		return rows, nil
	}
	if errors.Is(err, peering.ErrPageLimit) {
		return nil, errListDidNotEnd{noun: "VPC peerings", maxPages: catalog.maxPages}
	}
	resp, body, err := sdkHTTPResult(answer, err)
	if resp != nil {
		return nil, unreadPage(resp, body)
	}
	return nil, err
}

type clusterScope struct{ Client cluster.Client }

func (m *Meta) clusterScope() clusterScope {
	return clusterScope{Client: cluster.Client{Wire: m.Client.ClientInterface}}
}

func listClusters(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]cluster.Observation, bool) {
	scope := meta.clusterScope()
	return listByToken(diags, "clusters", func(token *string, size *int) (page[cluster.Observation], error) {
		got, resp, body, err := sdkResult(scope.Client.ListClusters(ctx, target.region, target.project,
			&k0rdent.ListClustersParams{PageToken: token, PageSize: size}))
		return decodePage(got, resp, body, err, func(payload *cluster.Page) page[cluster.Observation] {
			return page[cluster.Observation]{items: payload.Clusters, next: payload.NextPageToken}
		})
	})
}

func listInstanceGroups(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]instancegroup.Group, bool) {
	scope := meta.instanceGroupScope()
	return listByToken(diags, "instance groups", func(token *string, size *int) (page[instancegroup.Group], error) {
		got, err := scope.Client.ListInstanceGroups(ctx, target.region, target.project,
			&k0rdent.ListInstanceGroupsParams{PageToken: token, PageSize: size})
		return page[instancegroup.Group]{items: got.InstanceGroups, next: got.NextPageToken}, err
	})
}

type instanceGroupScope struct{ Client instancegroup.Client }

func (m *Meta) instanceGroupScope() instanceGroupScope {
	return instanceGroupScope{Client: instancegroup.Client{Wire: m.Client.ClientInterface}}
}

type fileStoreScope struct{ Client filestore.Client }

func (m *Meta) fileStoreScope() fileStoreScope {
	return fileStoreScope{Client: filestore.Client{Wire: m.Client.ClientInterface}}
}

func listFileStores(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]filestore.FileStore, bool) {
	scope := meta.fileStoreScope()
	pager := catalog
	rows := filestore.Items(ctx, &k0rdent.ListFileStoresParams{PageSize: &pager.size}, pager.maxPages,
		func(ctx context.Context, query *k0rdent.ListFileStoresParams) (filestore.Page, error) {
			return scope.Client.ListFileStores(ctx, target.region, target.project, query)
		})
	items, err := behavior.CollectItems(rows)
	return reportList(diags, "file stores", items, catalogLimitError(err, filestore.ErrPageLimit, "file stores", pager.maxPages))
}

type iamScope struct{ Client iam.Catalog }

func (m *Meta) iamScope() iamScope {
	return iamScope{Client: iam.Catalog{Wire: m.Client.ClientInterface}}
}

func listServiceAccounts(ctx context.Context, meta *Meta, org string, params k0rdent.ListServiceAccountsParams, diags *diag.Diagnostics) ([]iam.ServiceAccount, bool) {
	scope := meta.iamScope()
	return listByOffset(diags, "service accounts", func(sa iam.ServiceAccount) string { return sa.Id },
		func(offset, limit int32) (page[iam.ServiceAccount], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := scope.Client.ListServiceAccounts(ctx, org, &params)
			if errors.Is(err, k0rdent.ErrNotFound) {
				return page[iam.ServiceAccount]{}, refusePage(noSuchScope,
					fmt.Sprintf("No %s %q in organization %q to list service accounts at.", params.Scope, params.ScopeId, org))
			}
			return page[iam.ServiceAccount]{items: got.ServiceAccounts, total: got.TotalCount}, err
		})
}

func listServiceAccountCredentials(ctx context.Context, meta *Meta, org, account string, diags *diag.Diagnostics) ([]k0rdent.ServiceAccountCredential, bool) {
	var params k0rdent.ListServiceAccountCredentialsParams
	scope := meta.iamScope()
	return listByOffset(diags, "credentials", func(c k0rdent.ServiceAccountCredential) string { return deref(c.Id) },
		func(offset, limit int32) (page[k0rdent.ServiceAccountCredential], error) {
			params.Offset, params.Limit = &offset, &limit
			got, err := scope.Client.ListServiceAccountCredentials(ctx, org, account, &params)
			if errors.Is(err, k0rdent.ErrNotFound) {
				return page[k0rdent.ServiceAccountCredential]{}, refusePage(noSuchServiceAccount,
					fmt.Sprintf("No service account %q in organization %q.", account, org))
			}
			return page[k0rdent.ServiceAccountCredential]{items: got.Credentials, total: got.TotalCount}, err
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

type addressPoolScope struct{ Client addresspool.Operations }

func (m *Meta) addressPoolScope() addressPoolScope {
	return addressPoolScope{Client: addresspool.Operations{Wire: m.Client.ClientInterface}}
}
