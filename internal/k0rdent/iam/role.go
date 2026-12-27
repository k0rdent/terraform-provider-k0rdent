package iam

import (
	"cmp"
	"context"
	"net/http"
	"regexp"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

const listRoles = "listRoles"

var organizationRoleRoute = k0rdent.OperationInfo{Path: k0rdent.Operations[listRoles].Path + "/{id}"}.Route()

// RoleCatalogReader reads one page of roles with the caller's paging
// parameters.
type RoleCatalogReader func(context.Context, *k0rdent.ListRolesParams) (k0rdent.RolePage, error)

// RoleSelection narrows a role read to one scope and to display names matching
// a pattern. A nil field applies no filter.
type RoleSelection struct {
	Scope       *k0rdent.RoleScopes
	DisplayName *regexp.Regexp
}

// Select walks offset pages up to the given budgets and attempts, keeps the
// roles that match the selection, and returns them sorted by ID with whether the
// last walk stayed stable.
func (read RoleCatalogReader) Select(ctx context.Context, selection RoleSelection, size, maxPages, attempts int) ([]k0rdent.Role, bool, error) {
	rows, stable, err := behavior.ReadStableOffsetPages(size, maxPages, attempts,
		func(role k0rdent.Role) string { return role.Id },
		func(offset, limit int32) (behavior.OffsetPage[k0rdent.Role], error) {
			page, err := read(ctx, &k0rdent.ListRolesParams{Offset: &offset, Limit: &limit})
			result := behavior.OffsetPage[k0rdent.Role]{Total: page.TotalCount}
			if page.Roles != nil {
				result.Items = *page.Roles
			}
			return result, err
		})
	if err != nil {
		return nil, stable, err
	}
	rows = slices.DeleteFunc(rows, func(role k0rdent.Role) bool {
		return (selection.Scope != nil && !slices.Contains(role.Scopes, *selection.Scope)) ||
			(selection.DisplayName != nil && !selection.DisplayName.MatchString(role.DisplayName))
	})
	slices.SortFunc(rows, func(a, b k0rdent.Role) int { return cmp.Compare(a.Id, b.Id) })
	return rows, stable, nil
}

// ListRoles reads one page of roles and checks self links scoped to an organization.
func (c Catalog) ListRoles(ctx context.Context, orgID string, params *k0rdent.ListRolesParams, edits ...k0rdent.RequestEditorFn) (k0rdent.RolePage, error) {
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, listRoles, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListRoles(ctx, orgID, params, edits...)
	})
	if err != nil {
		return k0rdent.RolePage{}, err
	}
	page, err := behavior.Decode[k0rdent.RolePage](answer, listRoles, http.StatusOK)
	if err != nil || page.Roles == nil {
		return page, err
	}
	for _, role := range *page.Roles {
		if role.Id == "" || !roleInOrganization(role, orgID) {
			return k0rdent.RolePage{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, listRoles, "response contains a role with missing or conflicting identity")
		}
	}
	return page, nil
}

func roleInOrganization(role k0rdent.Role, orgID string) bool {
	if role.SelfLink == nil {
		return true
	}
	link, known := organizationRoleRoute.Params(*role.SelfLink)
	return !known || (link["orgId"] == orgID && link["id"] == role.Id)
}
