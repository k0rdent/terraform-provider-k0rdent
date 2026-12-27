package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/list"
	listschema "github.com/hashicorp/terraform-plugin-framework/list/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/instancegroup"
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
			var filter clusterListFilter
			filter.wantedID, filter.scoped = known(config.str("id", diags))
			filter.token, filter.provenance = known(config.str("create_token", diags))
			return appendVisibleRows(nil, rows, func(c cluster.Observation) listRow {
				return listRow{id: c.Id, display: c.DisplayName, state: stateString(c.State),
					excluded: filter.excludes(c.Id, createTokenOf(presentMap(c.Tags)))}
			}, func(id string) map[string]string {
				return scopedIdentity(target, "id", id)
			})
		},
	}
}

func instanceGroupListSpec() listSpec {
	return listSpec{
		suffix:      instanceGroupResourceSuffix,
		newResource: newInstanceGroupResource,
		description: "Every instance group in a project. " + goingAwayNote,
		attributes:  scopedAttributes(nil),
		find: listScopedRows(listInstanceGroups, func(g instancegroup.Group) listRow {
			return listRow{id: g.Id, display: g.DisplayName, state: stateString(g.State)}
		}),
	}
}

func fileStoreListSpec() listSpec {
	return listSpec{
		suffix:      fileStoreResourceSuffix,
		newResource: newFileStoreResource,
		description: "Every file store in a project. " + goingAwayNote,
		attributes:  scopedAttributes(nil),
		find: listScopedRows(listFileStores, func(s filestore.FileStore) listRow {
			return listRow{id: s.Id, display: s.DisplayName, state: stateString(s.State)}
		}),
	}
}

func projectListSpec() listSpec {
	return listSpec{
		suffix:      projectResourceSuffix,
		newResource: newProjectResource,
		description: "Every project the provider's credential can see, in one organization or in all " +
			"of them. " + goingAwayNote,
		attributes: map[string]listschema.Attribute{
			nameOrganizationID: listschema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Organization to search. Left out, every organization the credential can see is searched.",
				Validators:          idValidators(),
			},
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
		description: "Every webhook subscription the provider's credential can see. The list shows each subscription by ID " +
			"and omits its URL because the URL can carry a token. As before, the `url` remains in the object `include_resource` " +
			"returns and in state after adoption. An imported subscription has no signing " +
			"secret in state. The platform returns the secret only when it's set. See the import guide for " +
			"what a plan does when you set one.",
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

// clusterListFilter narrows the cluster list to the configured id and create
// token. scoped and provenance say whether each was configured.
type clusterListFilter struct {
	wantedID, token    string
	scoped, provenance bool
}

// excludes reports a row with a different id than the configured one, or
// whose create token doesn't prove it is the configured create.
func (f clusterListFilter) excludes(id, candidateToken string) bool {
	return (f.scoped && id != f.wantedID) || (f.provenance && unprovenToken(f.token, candidateToken))
}

// unprovenToken reports a candidate whose create token doesn't prove it is
// the wanted cluster: either token is missing, or the two differ.
func unprovenToken(want, candidate string) bool {
	return want == "" || candidate == "" || candidate != want
}
