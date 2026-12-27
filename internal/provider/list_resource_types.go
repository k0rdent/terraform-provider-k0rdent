package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/list"
	listschema "github.com/hashicorp/terraform-plugin-framework/list/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func listSpecs() []listSpec {
	return []listSpec{
		clusterListSpec(),
		instanceGroupListSpec(),
		networkListSpec(),
		subnetListSpec(),
		securityGroupListSpec(),
		vpcPeeringListSpec(),
		vpcSecurityGroupsListSpec(),
		fileStoreListSpec(),
		projectListSpec(),
		webhookSubscriptionListSpec(),
	}
}

const goingAwayNote = "An object being deleted is left out: adopting it plans against something " +
	"about to be gone."

func clusterListSpec() listSpec {
	return listSpec{
		suffix:      clusterResourceSuffix,
		newResource: newClusterResource,
		description: "Every cluster in a project, optionally narrowed to an exact id and create token. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			"id": listschema.StringAttribute{
				Optional:            true,
				Validators:          []validator.String{urlSafeIdentifier},
				MarkdownDescription: "Only return the cluster with this exact id. Omit to list every cluster in scope.",
			},
			"create_token": listschema.StringAttribute{
				Optional:   true,
				Validators: []validator.String{createTokenNonBlankValidator()},
				MarkdownDescription: "Only return clusters whose `terraform-provider-k0rdent/create-token` tag " +
					"exactly matches this value. Empty and whitespace-only values are refused. An empty result can " +
					"mean the object is absent or the provenance " +
					"doesn't match. Run the same query with only `id` to tell those cases apart. Don't match by " +
					"tag alone: pair this with `id` so the result is the interrupted create this configuration owns.",
			},
		}),
		find: func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
			target, ok := listScope(meta, config, diags)
			if !ok {
				return nil
			}
			rows, ok := listClusters(ctx, meta, target, diags)
			if !ok {
				return nil
			}
			wantedID, scoped := known(config.str("id", diags))
			token, provenance := known(config.str("create_token", diags))
			var out []listedObject
			for _, c := range rows {
				candidateToken := createTokenOf(presentMap(c.Tags))
				if c.Id == "" || goingAway(stateString(c.State)) || (scoped && c.Id != wantedID) ||
					(provenance && (token == "" || candidateToken == "" || candidateToken != token)) {
					continue
				}
				out = append(out, listedObject{scopedIdentity(target, "id", c.Id), displayName(c.DisplayName, c.Id)})
			}
			return out
		},
	}
}

func instanceGroupListSpec() listSpec {
	return listSpec{
		suffix:      instanceGroupResourceSuffix,
		newResource: newInstanceGroupResource,
		description: "Every instance group in a project. " + goingAwayNote,
		attributes:  scopedAttributes(nil),
		find: listScopedRows(listInstanceGroups, func(g k0rdent.InstanceGroup) listRow {
			return listRow{id: g.Id, display: g.DisplayName, state: stateString(g.State)}
		}),
	}
}

type listScopedFetch[T any] func(context.Context, *Meta, clusterTarget, *diag.Diagnostics) ([]T, bool)

func listScopedRows[T any](rows listScopedFetch[T], project func(T) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return listScopedCatalog(rows, false, func(row T, _ bool, _ *diag.Diagnostics) listRow {
		return project(row)
	})
}

func listScopedOwnedRows[T any](rows listScopedFetch[T], project func(T, bool, *diag.Diagnostics) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return listScopedCatalog(rows, true, project)
}

func listScopedCatalog[T any](rows listScopedFetch[T], ownershipFilter bool,
	project func(T, bool, *diag.Diagnostics) listRow) func(context.Context, *Meta, listConfig, *diag.Diagnostics) []listedObject {
	return func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
		target, ok := listScope(meta, config, diags)
		owned := false
		if ownershipFilter {
			owned = config.flag(nameIncludePlatformOwned, diags)
		}
		if !ok || diags.HasError() {
			return nil
		}
		found, ok := rows(ctx, meta, target, diags)
		if !ok {
			return nil
		}
		return appendVisibleRows(nil, found, func(row T) listRow {
			return project(row, owned, diags)
		}, func(id string) map[string]string {
			return scopedIdentity(target, "id", id)
		})
	}
}

func networkListSpec() listSpec {
	return listSpec{
		suffix:      networkResourceSuffix,
		newResource: newNetworkResource,
		description: "Every network in a project that a tenant made. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			nameIncludePlatformOwned: listPlatformOwnedAttribute("networks", nameClusterID),
		}),
		find: listScopedOwnedRows(listNetworks, func(n k0rdent.Network, owned bool, diags *diag.Diagnostics) listRow {
			view, err := networkViewOf(n)
			if err != nil {
				diags.AddWarning("A network in this project was left out", redactDiagnosticText(err.Error()))
				return listRow{}
			}
			return listRow{id: view.id, display: view.displayName, state: view.state,
				excluded: view.clusterID != nil && !owned}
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
			network, named := known(config.str(nameNetwork, diags))
			if !scoped || diags.HasError() {
				return nil
			}
			return listChildren(listParent{target: target, name: network, named: named, key: nameNetwork, noun: nameNetwork}, diags,
				func() ([]string, bool) { return subnetNetworkIDs(ctx, meta, target, diags) },
				func(parent string, d *diag.Diagnostics) ([]k0rdent.Subnet, bool) {
					return listSubnets(ctx, meta, target, parent, d)
				},
				func(s k0rdent.Subnet) listRow {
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
	for _, n := range rows {
		if view, err := networkViewOf(n); err == nil && view.id != "" && !goingAway(view.state) {
			ids = append(ids, view.id)
		}
	}
	return ids, true
}

type listParent struct {
	target          clusterTarget
	name, key, noun string
	named           bool
}

type listRow struct {
	id, state string
	display   *string
	excluded  bool
}

func (r listRow) visible() bool {
	return r.id != "" && !goingAway(r.state) && !r.excluded
}

func appendVisibleRows[T any](out []listedObject, rows []T, project func(T) listRow, identity func(string) map[string]string) []listedObject {
	for _, item := range rows {
		row := project(item)
		if row.visible() {
			out = append(out, listedObject{identity(row.id), displayName(row.display, row.id)})
		}
	}
	return out
}

func listChildren[T any](parent listParent, diags *diag.Diagnostics,
	discover func() ([]string, bool), children func(string, *diag.Diagnostics) ([]T, bool),
	row func(T) listRow) []listedObject {
	parents := []string{parent.name}
	if !parent.named {
		var ok bool
		parents, ok = discover()
		if !ok {
			return nil
		}
	}
	var out []listedObject
	found := underEach(parents, parent.noun, !parent.named, diags, func(id string, d *diag.Diagnostics) bool {
		children, ok := children(id, d)
		out = appendVisibleRows(out, children, row, func(child string) map[string]string {
			return scopedIdentity(parent.target, "id", child, parent.key, id)
		})
		return ok
	})
	if !found {
		return nil
	}
	return out
}

func securityGroupListSpec() listSpec {
	return listSpec{
		suffix:      securityGroupResourceSuffix,
		newResource: newSecurityGroupResource,
		description: "Every security group in a project that a tenant made. " + goingAwayNote,
		attributes: scopedAttributes(map[string]listschema.Attribute{
			nameIncludePlatformOwned: listPlatformOwnedAttribute("security groups, each VPC's default,", nameOwnerKind),
		}),
		find: listScopedOwnedRows(listSecurityGroupsForAdoption, func(g k0rdent.SecurityGroup, owned bool, _ *diag.Diagnostics) listRow {
			return listRow{id: g.Id, display: g.DisplayName, state: stateString(g.State),
				excluded: g.OwnerKind != nil && !owned}
		}),
	}
}

func listSecurityGroupsForAdoption(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.SecurityGroup, bool) {
	return listSecurityGroups(ctx, meta, target, k0rdent.ListSecurityGroupsParams{}, diags)
}

func vpcsIn(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]k0rdent.VPC, bool) {
	rows, ok := listVPCs(ctx, meta, target, k0rdent.ListVPCsParams{}, diags)
	if !ok {
		return nil, false
	}
	out := rows[:0]
	for _, v := range rows {
		if v.Id != "" && !goingAway(stateString(v.State)) {
			out = append(out, v)
		}
	}
	return out, true
}

func peeringVPCIDs(ctx context.Context, meta *Meta, target clusterTarget, diags *diag.Diagnostics) ([]string, bool) {
	rows, ok := vpcsIn(ctx, meta, target, diags)
	if !ok {
		return nil, false
	}
	var ids []string
	for _, v := range rows {
		ids = append(ids, v.Id)
	}
	return ids, true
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
			rows, ok := vpcsIn(ctx, meta, target, diags)
			if !ok {
				return nil
			}
			out := make([]listedObject, 0, len(rows))
			for _, v := range rows {
				out = append(out, listedObject{scopedIdentity(target, "vpc", v.Id), displayName(v.DisplayName, v.Id)})
			}
			return out
		},
	}
}

func fileStoreListSpec() listSpec {
	return listSpec{
		suffix:      fileStoreResourceSuffix,
		newResource: newFileStoreResource,
		description: "Every file store in a project. " + goingAwayNote,
		attributes:  scopedAttributes(nil),
		find: listScopedRows(listFileStores, func(s k0rdent.FileStore) listRow {
			return listRow{id: s.Id, display: s.DisplayName, state: stateString(s.State)}
		}),
	}
}

func listOrganizationAttribute(required bool, what string) listschema.StringAttribute {
	return listschema.StringAttribute{
		Required:            required,
		Optional:            !required,
		MarkdownDescription: "Organization to search. " + what,
		Validators:          idValidators(),
	}
}

func projectListSpec() listSpec {
	return listSpec{
		suffix:      projectResourceSuffix,
		newResource: newProjectResource,
		description: "Every project the provider's credential can see, in one organization or in all " +
			"of them. " + goingAwayNote,
		attributes: map[string]listschema.Attribute{
			nameOrganizationID: listOrganizationAttribute(false,
				"Left out, every organization the credential can see is searched."),
		},
		find: func(ctx context.Context, meta *Meta, config listConfig, diags *diag.Diagnostics) []listedObject {
			var params k0rdent.ListProjectsParams
			if org, ok := known(config.str(nameOrganizationID, diags)); ok {
				params.OrganizationId = &org
			}
			if diags.HasError() {
				return nil
			}
			rows, ok := listProjects(ctx, meta, params, diags)
			if !ok {
				return nil
			}
			var out []listedObject
			for _, p := range rows {
				id, org := deref(p.Id), deref(p.OrganizationId)
				if id == "" || org == "" || goingAway(stateString(p.Status)) {
					continue
				}
				out = append(out, listedObject{map[string]string{nameOrganizationID: org, "id": id},
					displayName(p.DisplayName, id)})
			}
			return out
		},
	}
}

func webhookSubscriptionListSpec() listSpec {
	return listSpec{
		suffix:      webhookSubscriptionResourceSuffix,
		newResource: newWebhookSubscriptionResource,
		description: "Every webhook subscription the provider's credential can see. Each is shown by " +
			"its id, never its URL, since a receiver's URL can carry a token: `url` is in the object " +
			"`include_resource` returns, and in state once adopted, as it always was. An adopted " +
			"subscription has no signing secret in state, since the platform " +
			"answers it only when it's set: the import guide says what a configuration that sets one " +
			"plans.",
		attributes: map[string]listschema.Attribute{},
		find: func(ctx context.Context, meta *Meta, _ listConfig, diags *diag.Diagnostics) []listedObject {
			rows, d := listWebhookSubscriptions(ctx, meta)
			diags.Append(d...)
			if diags.HasError() {
				return nil
			}
			out := make([]listedObject, 0, len(rows))
			for _, s := range rows {
				id := s.Id.String()
				out = append(out, listedObject{map[string]string{"id": id}, id})
			}
			return out
		},
	}
}

func listResources() []func() list.ListResource {
	specs := listSpecs()
	out := make([]func() list.ListResource, 0, len(specs))
	for _, spec := range specs {
		out = append(out, func() list.ListResource { return &listResource{spec: spec} })
	}
	return out
}
