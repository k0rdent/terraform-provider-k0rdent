package instance

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

var instanceRoute = k0rdent.Operations["getInstance"].Route()

// Operations reads instances and submits power actions through a generated wire
// client, applying Policy to every attempt.
type Operations struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// GetInstance reads one instance and refuses a reply that identifies another
// instance, project, or region.
func (c Operations) GetInstance(ctx context.Context, region, project, id string, params *k0rdent.GetInstanceParams, edits ...k0rdent.RequestEditorFn) (Observation, error) {
	result, err := c.GetInstanceWithResponse(ctx, region, project, id, params, edits...)
	return result.Value, err
}

// GetInstanceWithResponse also preserves the raw answer for prewrite scope checks.
func (c Operations) GetInstanceWithResponse(ctx context.Context, region, project, id string, params *k0rdent.GetInstanceParams, edits ...k0rdent.RequestEditorFn) (behavior.Result[Observation], error) {
	scope := instanceScope{region: region, project: project, id: id}
	return checkedResult(ctx, c.Policy, http.MethodGet, "getInstance", http.StatusOK, scope.observationProblem,
		func(ctx context.Context) (*http.Response, error) {
			return c.Wire.GetInstance(ctx, region, project, id, params, edits...)
		})
}

// ListInstances reads one page and refuses a reply with a missing array,
// mismatched paging, or rows outside the requested scope.
func (c Operations) ListInstances(ctx context.Context, region, project string, params *k0rdent.ListInstancesParams, edits ...k0rdent.RequestEditorFn) (Page, error) {
	scope := instanceScope{region: region, project: project}
	return checkedReply(ctx, c.Policy, http.MethodGet, "listInstances", http.StatusOK,
		func(page Page) string { return scope.pageProblem(page, params) },
		func(ctx context.Context) (*http.Response, error) {
			return c.Wire.ListInstances(ctx, region, project, params, edits...)
		})
}

// ExecuteInstancePowerAction submits one action and checks the accepted observation.
func (c Operations) ExecuteInstancePowerAction(ctx context.Context, region, project, id, action string, edits ...k0rdent.RequestEditorFn) (Observation, error) {
	scope := instanceScope{region: region, project: project, id: id}
	return checkedReply(ctx, c.Policy, http.MethodPost, "executeInstancePowerAction", http.StatusAccepted, scope.observationProblem,
		func(ctx context.Context) (*http.Response, error) {
			return c.Wire.ExecuteInstancePowerAction(ctx, region, project, id, action, edits...)
		})
}

func checkedReply[T any](ctx context.Context, policy behavior.RetryPolicy, method, operation string, status int, check func(T) string, send func(context.Context) (*http.Response, error)) (T, error) {
	result, err := checkedResult(ctx, policy, method, operation, status, check, send)
	return result.Value, err
}

func checkedResult[T any](ctx context.Context, policy behavior.RetryPolicy, method, operation string, status int, check func(T) string, send func(context.Context) (*http.Response, error)) (behavior.Result[T], error) {
	var zero behavior.Result[T]
	result, err := behavior.Receive[T](ctx, policy, method, operation, status, send)
	if err != nil {
		return zero, err
	}
	if problem := check(result.Value); problem != "" {
		return zero, k0rdent.NewAPIErrorWithMessage(result.Answer.HTTP, result.Answer.Body, operation, problem)
	}
	return result, nil
}

type instanceScope struct {
	region, project, id string
}

func (s instanceScope) observationProblem(value Observation) string {
	const different = "response identifies a different instance, project, or region"
	expectedID := s.id
	if value.Id != nil && *value.Id != "" {
		if expectedID != "" && *value.Id != expectedID {
			return different
		}
		expectedID = *value.Id
	}
	if value.SelfLink != nil {
		if link, known := instanceRoute.Params(*value.SelfLink); known &&
			(link["region"] != s.region || link["project"] != s.project || (expectedID != "" && link["id"] != expectedID)) {
			return different
		}
	}
	return ""
}

func (s instanceScope) pageProblem(page Page, params *k0rdent.ListInstancesParams) string {
	if page.Instances == nil {
		return "response is missing required array instances"
	}
	var query k0rdent.ListInstancesParams
	if params != nil {
		query = *params
	}
	if problem := page.pagingPage().PagingProblem(pagingOf(query), query.IncludeTotal); problem != "" {
		return problem
	}
	for _, observation := range page.Instances {
		if problem := s.observationProblem(observation); problem != "" {
			return problem
		}
	}
	return ""
}
