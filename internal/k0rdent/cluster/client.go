// Package cluster adds shared client behavior to generated cluster models.
package cluster

import (
	"context"
	"iter"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Client issues cluster requests through a generated wire client and decodes
// successful bodies into observations. Policy controls retries and request
// timeouts for every call.
type Client struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// GetCluster reads one cluster and returns the decoded observation along with
// any request, status, or decoding error.
func (c Client) GetCluster(ctx context.Context, region, project, id string, params *k0rdent.GetClusterParams) (behavior.Result[Observation], error) {
	return c.GetClusterWithEditors(ctx, region, project, id, params)
}

// GetClusterWithEditors reads one cluster after applying the given request
// editors, which can add headers or credentials to the call.
func (c Client) GetClusterWithEditors(ctx context.Context, region, project, id string, params *k0rdent.GetClusterParams, edits ...k0rdent.RequestEditorFn) (behavior.Result[Observation], error) {
	return behavior.Receive[Observation](ctx, c.Policy, http.MethodGet, "getCluster", http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetCluster(ctx, region, project, id, params, edits...)
	})
}

// ListClusters reads one page of clusters in a region and project.
func (c Client) ListClusters(ctx context.Context, region, project string, params *k0rdent.ListClustersParams) (behavior.Result[Page], error) {
	return c.ListClustersWithEditors(ctx, region, project, params)
}

// ListClustersWithEditors reads one page of clusters with extra request editors
// applied. A reply that omits the clusters array is only accepted for a request
// without offset, limit, or total parameters and a reply without paging
// metadata.
func (c Client) ListClustersWithEditors(ctx context.Context, region, project string, params *k0rdent.ListClustersParams, edits ...k0rdent.RequestEditorFn) (behavior.Result[Page], error) {
	const operation = "listClusters"
	result, err := behavior.Receive[Page](ctx, c.Policy, http.MethodGet, operation, http.StatusOK, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.ListClusters(ctx, region, project, params, edits...)
	})
	if err != nil || ValidListPage(result.Value, params) {
		return result, err
	}
	failure := k0rdent.NewAPIErrorForOperation(result.Answer.HTTP, result.Answer.Body, operation)
	failure.Message = "response is missing required array clusters"
	return behavior.Result[Page]{}, failure
}

// ValidListPage reports whether a decoded cluster page is structurally valid.
// The clusters array may be missing only when the request set no offset, limit,
// or total parameter and the reply carries no paging metadata.
func ValidListPage(page Page, params *k0rdent.ListClustersParams) bool {
	legacyCursor := params == nil || (params.Offset == nil && params.Limit == nil && params.IncludeTotal == nil)
	return (behavior.Page[Observation]{
		Items: page.Clusters, Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken,
	}).ValidCollection(legacyCursor)
}

// AllClusters iterates every cluster in a region and project. The walk yields an
// error and stops when a page cannot be read or after the shared page budget is
// spent.
func (c Client) AllClusters(ctx context.Context, region, project string, params *k0rdent.ListClustersParams) iter.Seq2[Observation, error] {
	return c.AllClustersWithEditors(ctx, region, project, params)
}

// AllClustersWithEditors iterates every cluster with extra request editors
// applied to each page read. The sequence yields an error and stops when a page
// cannot be read or the shared page budget is spent.
func (c Client) AllClustersWithEditors(ctx context.Context, region, project string, params *k0rdent.ListClustersParams, edits ...k0rdent.RequestEditorFn) iter.Seq2[Observation, error] {
	var query k0rdent.ListClustersParams
	if params != nil {
		query = *params
	}
	paging := behavior.Paging{Offset: query.Offset, Limit: query.Limit, PageToken: query.PageToken, PageSize: query.PageSize}
	return behavior.PageItems(ctx, paging, func(ctx context.Context, position behavior.Paging) (behavior.Page[Observation], error) {
		next := query
		next.Offset, next.Limit = position.Offset, position.Limit
		next.PageToken, next.PageSize = position.PageToken, position.PageSize
		page, err := c.ListClustersWithEditors(ctx, region, project, &next, edits...)
		return behavior.Page[Observation]{Items: page.Value.Clusters, Offset: page.Value.Offset, Limit: page.Value.Limit,
			Total: page.Value.TotalCount, NextToken: page.Value.NextPageToken}, err
	})
}

// WaitForCluster polls a cluster until it becomes active or failed and returns
// the last observation read. It fails when interval is not positive, when the
// cluster reaches a failed state, or when ctx is cancelled, and the returned
// observation is then the most recent one seen.
func (c Client) WaitForCluster(ctx context.Context, region, project, id string, interval time.Duration) (Observation, error) {
	options := behavior.WaitOptions{
		Interval: interval,
		Success:  []string{string(k0rdent.ClusterStateActive)},
		Failure:  []string{string(k0rdent.ClusterStateFailed)},
	}
	return behavior.Wait(ctx, id, options, func(ctx context.Context) (Observation, string, error) {
		result, err := c.GetCluster(ctx, region, project, id, nil)
		return result.Value, string(LifecycleState(result.Value)), err
	})
}
