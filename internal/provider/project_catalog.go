package provider

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/project"
)

type projectScope struct {
	Client project.Client
}

func (m *Meta) projectScope() projectScope {
	return projectScope{Client: project.FromClient(m.Client.ClientInterface, behavior.RetryPolicy{})}
}

func (m *Meta) readProject(ctx context.Context, org, id string) (*k0rdent.Project, *http.Response, []byte, error) {
	return projectResult(m.projectScope().Client.GetProjectInOrg(ctx, org, id))
}

func projectResult(receipt project.Receipt, err error) (*k0rdent.Project, *http.Response, []byte, error) {
	resp, raw, err := sdkHTTPResult(receipt.Answer, err)
	if err != nil || resp == nil || resp.StatusCode != http.StatusOK {
		return nil, resp, raw, err
	}
	return &receipt.Project, resp, raw, nil
}

func listProjects(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams, diags *diag.Diagnostics) ([]k0rdent.Project, bool) {
	return listByOffsetAt(diags, projectCatalogPager(), "projects", projectKey, projectPages(ctx, meta, params))
}

func readProjects(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams) ([]k0rdent.Project, error) {
	return readByOffsetAt(projectCatalogPager(), "projects", projectKey, projectPages(ctx, meta, params))
}

// projectsSeen is readProjects for a caller that can use an incomplete list.
// Rows come one per request, so in a busy organization the catalog can change
// during every read of it. Then it returns each project as it was last read.
func projectsSeen(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams) ([]k0rdent.Project, bool) {
	var seen []k0rdent.Project
	fetch := projectPages(ctx, meta, params)
	rows, err := readByOffsetAt(projectCatalogPager(), "projects", projectKey, func(offset, limit int32) (page[k0rdent.Project], error) {
		got, err := fetch(offset, limit)
		seen = append(seen, got.items...)
		return got, err
	})
	if _, unsettled := errors.AsType[errListDidNotSettle](err); unsettled {
		slices.Reverse(seen)
		rows = behavior.FirstOfEach(seen, projectKey)
		slices.Reverse(rows)
		return rows, true
	}
	return rows, err == nil
}

// The project and organization APIs can answer one row per request. Allow
// enough pages for that case and one probe for the end of the catalog.
func projectCatalogPager() pager {
	return pager{size: OffsetPageLimit, maxPages: maxCatalogRows + 1, maxRows: maxCatalogRows}
}

func projectKey(p k0rdent.Project) string { return deref(p.OrganizationId) + "/" + deref(p.Id) }

func projectPages(ctx context.Context, meta *Meta, params k0rdent.ListProjectsParams) func(offset, limit int32) (page[k0rdent.Project], error) {
	return func(offset, limit int32) (page[k0rdent.Project], error) {
		params.Offset, params.Limit = &offset, &limit
		got, err := meta.projectScope().Client.ListProjects(ctx, &params)
		return page[k0rdent.Project]{items: derefOrNil(got.Projects), total: got.TotalCount}, err
	}
}
