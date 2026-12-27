package securitygroup

import (
	"cmp"
	"context"
	"net/http"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// CatalogReader reads one offset addressed page of security groups. Its All
// method walks the catalog with that reader.
type CatalogReader func(context.Context, *k0rdent.ListSecurityGroupsParams) (Page, error)

// All keeps the service order and returns the last walk if the catalog keeps changing.
func (read CatalogReader) All(ctx context.Context, params k0rdent.ListSecurityGroupsParams, size, maxPages, attempts int) ([]Group, bool, error) {
	return behavior.ReadStableOffsetPages(size, maxPages, attempts,
		func(group Group) string { return group.Id },
		func(offset, limit int32) (behavior.OffsetPage[Group], error) {
			next := params
			next.Offset, next.Limit = &offset, &limit
			page, err := read(ctx, &next)
			return behavior.OffsetPage[Group]{Items: page.SecurityGroups, Total: page.TotalCount}, err
		})
}

// SelectByID orders groups in place by ID and can exclude platform-owned groups.
func SelectByID(groups []Group, tenantOnly bool) []Group {
	if tenantOnly {
		groups = slices.DeleteFunc(groups, func(group Group) bool { return !group.IsTenantOwned() })
	}
	slices.SortStableFunc(groups, func(a, b Group) int { return cmp.Compare(a.Id, b.Id) })
	return groups
}

// ListPage reads one page of groups in a region and project. When
// requireComplete is set, every group in the page must carry both rule arrays.
func (c Client) ListPage(ctx context.Context, requireComplete bool, region, project string, params *k0rdent.ListSecurityGroupsParams, edits ...k0rdent.RequestEditorFn) (Page, error) {
	return ReadPage(ctx, c.policy, params, requireComplete, func(ctx context.Context) (*http.Response, error) {
		return c.wire.ListSecurityGroups(ctx, region, project, params, edits...)
	})
}

// ReadPage accepts sparse summaries and omitted empty initial offset arrays from older servers.
func ReadPage(ctx context.Context, policy behavior.RetryPolicy, params *k0rdent.ListSecurityGroupsParams,
	requireComplete bool, send func(context.Context) (*http.Response, error)) (Page, error) {
	const operation = "listSecurityGroups"
	answer, err := behavior.Send(ctx, policy, http.MethodGet, operation, send)
	if err != nil {
		return Page{}, err
	}
	page, err := behavior.Decode[Page](answer, operation, http.StatusOK)
	if err != nil {
		return Page{}, err
	}
	if message := page.collectionProblem(params, requireComplete); message != "" {
		return Page{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, message)
	}
	if requireComplete {
		for _, group := range page.SecurityGroups {
			if err := group.CheckRuleLists(answer.HTTP, answer.Body, operation); err != nil {
				return Page{}, err
			}
		}
	}
	return page, nil
}

func (p Page) collectionProblem(params *k0rdent.ListSecurityGroupsParams, requireComplete bool) string {
	explicitOffset := securityGroupOffsetRequest(params)
	continuation := params != nil && ((params.Offset != nil && *params.Offset > 0) ||
		(params.PageToken != nil && *params.PageToken != ""))
	hasRows := p.TotalCount != nil && *p.TotalCount > 0
	switch {
	case p.SecurityGroups == nil && (requireComplete || continuation || hasRows):
		return "response is missing required array securityGroups"
	case explicitOffset && p.NextPageToken != nil && *p.NextPageToken != "":
		return "response includes a continuation cursor for an offset request"
	default:
		return ""
	}
}

func securityGroupOffsetRequest(params *k0rdent.ListSecurityGroupsParams) bool {
	return params != nil && (params.Offset != nil || params.Limit != nil) &&
		params.PageToken == nil && params.PageSize == nil
}
