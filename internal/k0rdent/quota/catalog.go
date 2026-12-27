package quota

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Catalog reads tenant quotas through a shared wire client. Wire carries the
// transport and Policy decides which failures are retried.
type Catalog struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// ProfileDisplayName returns the display name of the quota profile, or nil
// when the reply carried no profile.
func ProfileDisplayName(v k0rdent.TenantQuotaView) *string {
	if v.Profile == nil {
		return nil
	}
	return &v.Profile.DisplayName
}

// GetTenantQuota reads the quota view for an organization. It returns an error
// when the reply is missing its dimensions or names another quota target.
func (c Catalog) GetTenantQuota(ctx context.Context, orgID string, edits ...k0rdent.RequestEditorFn) (k0rdent.TenantQuotaView, error) {
	return c.read(ctx, "getTenantQuota", orgID, "", func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetTenantQuota(ctx, orgID, edits...)
	})
}

// GetProjectQuota reads the quota view for one project in an organization. It
// returns an error when the reply is missing its dimensions or names another
// quota target.
func (c Catalog) GetProjectQuota(ctx context.Context, orgID, projectID string, edits ...k0rdent.RequestEditorFn) (k0rdent.TenantQuotaView, error) {
	return c.read(ctx, "getProjectQuota", orgID, projectID, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetProjectQuota(ctx, orgID, projectID, edits...)
	})
}

func (c Catalog) read(ctx context.Context, operation, orgID, projectID string, send func(context.Context) (*http.Response, error)) (k0rdent.TenantQuotaView, error) {
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, send)
	if err != nil {
		return k0rdent.TenantQuotaView{}, err
	}
	view, err := behavior.Decode[k0rdent.TenantQuotaView](answer, operation, http.StatusOK)
	if err != nil {
		return k0rdent.TenantQuotaView{}, err
	}
	if problem := quotaProblem(view, orgID, projectID); problem != "" {
		failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
		failure.Message = problem
		return k0rdent.TenantQuotaView{}, failure
	}
	return view, nil
}

func quotaProblem(view k0rdent.TenantQuotaView, orgID, projectID string) string {
	if view.Dimensions == nil {
		return "response has no quota dimensions array"
	}
	seen := make(map[string]bool, len(view.Dimensions))
	for _, dimension := range view.Dimensions {
		if dimension.Dimension == "" || seen[dimension.Dimension] {
			return "response has an empty or repeated quota dimension"
		}
		seen[dimension.Dimension] = true
		if problem := quotaScopesProblem(dimension.Scopes, orgID, projectID); problem != "" {
			return problem
		}
		if problem := quotaHeadroomProblem(dimension.Headroom, dimension.BindingScope, dimension.Scopes); problem != "" {
			return problem
		}
	}
	return ""
}

func quotaScopesProblem(scopes []k0rdent.QuotaViewScope, orgID, projectID string) string {
	const tenant = k0rdent.QuotaViewScopeScopeTenant
	const project = k0rdent.QuotaViewScopeScopeProject
	if len(scopes) == 0 || scopes[0].Scope != tenant {
		return "quota dimension has no leading tenant scope"
	}
	projectSeen := false
	for i, scope := range scopes {
		if negativeCount(scope.Limit) || negativeCount(scope.Used) || negativeCount(scope.Headroom) {
			return "quota scope reports a negative limit, usage, or headroom"
		}
		if quotaScopeDisagrees(scope, orgID, projectID) {
			return "response identifies a different quota target"
		}
		if (scope.Scope == tenant && i != 0) || (scope.Scope == project && projectSeen) {
			return "quota dimension has a repeated tenant or project scope"
		}
		projectSeen = projectSeen || scope.Scope == project
	}
	return ""
}

func quotaHeadroomProblem(headroom *int64, binding *k0rdent.TenantQuotaViewDimensionsBindingScope, scopes []k0rdent.QuotaViewScope) string {
	const tenant = k0rdent.QuotaViewScopeScopeTenant
	const project = k0rdent.QuotaViewScopeScopeProject
	if negativeCount(headroom) {
		return "quota dimension reports negative headroom"
	}
	var bound k0rdent.QuotaViewScopeScope
	if binding != nil {
		bound = k0rdent.QuotaViewScopeScope(*binding)
	}
	bindingFound := !bound.Valid()
	for _, scope := range scopes {
		bindingFound = bindingFound || scope.Scope == bound
		if headroom == nil || scope.Headroom == nil {
			continue
		}
		switch {
		case *scope.Headroom < *headroom:
			return "quota dimension headroom exceeds a reported scope's headroom"
		case scope.Scope == bound && *scope.Headroom > *headroom:
			return "quota dimension headroom disagrees with its binding scope"
		case scope.Scope == project && bound == tenant && *scope.Headroom == *headroom:
			return "quota dimension reports the tenant as binding when the project has the same headroom"
		}
	}
	if !bindingFound {
		return "quota dimension names a binding scope that is absent"
	}
	return ""
}

func negativeCount(count *int64) bool {
	return count != nil && *count < 0
}

func quotaScopeDisagrees(scope k0rdent.QuotaViewScope, orgID, projectID string) bool {
	switch scope.Scope {
	case k0rdent.QuotaViewScopeScopeTenant:
		return scope.TargetId != orgID
	case k0rdent.QuotaViewScopeScopeProject:
		return projectID == "" || scope.TargetId != projectID
	default:
		return false
	}
}
