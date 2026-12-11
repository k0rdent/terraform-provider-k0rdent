package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func listProjects(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams, diags *diag.Diagnostics) ([]k0rdent.Project, bool) {
	return listByOffset(diags, "projects", projectKey, projectPages(ctx, meta, params))
}

func readProjects(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams) ([]k0rdent.Project, error) {
	return readByOffset("projects", projectKey, projectPages(ctx, meta, params))
}

func projectKey(p k0rdent.Project) string { return deref(p.OrganizationId) + "/" + deref(p.Id) }

func projectPages(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams) func(offset, limit int32) (page[k0rdent.Project], error) {
	return func(offset, limit int32) (page[k0rdent.Project], error) {
		params.Offset, params.Limit = &offset, &limit
		got, err := meta.Client.ListProjectsWithResponse(ctx, &params)
		return listPageFromResponse(got, err, func(payload *k0rdent.ProjectPage) page[k0rdent.Project] {
			return page[k0rdent.Project]{items: rowsOf(payload.Projects), total: payload.TotalCount}
		})
	}
}
