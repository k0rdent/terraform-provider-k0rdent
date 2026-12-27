package instancegroup

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// FromWire adapts the generated group fixtures used by Terraform state tests.
// Those projections use pool counts. SDK reads decode embedded hosts directly.
func FromWire(group k0rdent.InstanceGroup) Group {
	result := Group{instanceGroupFields: instanceGroupFields(group)}
	if group.NodePools != nil {
		result.NodePools = make([]NodePool, 0, len(*group.NodePools))
		for _, pool := range *group.NodePools {
			result.NodePools = append(result.NodePools, NodePool{
				instanceGroupNodePoolFields: instanceGroupNodePoolFields(pool),
				DesiredCount:                int64(pool.DesiredCount),
				HostsFired:                  widePoolCount(pool.HostsFired),
				ReadyCount:                  widePoolCount(pool.ReadyCount),
				NotReadyCount:               widePoolCount(pool.NotReadyCount),
			})
		}
	}
	return result
}

func widePoolCount(count *int32) *int64 {
	if count == nil {
		return nil
	}
	return new(int64(*count))
}

// Client reads and writes instance groups through a generated wire client and
// applies Policy to every attempt.
type Client struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// GetInstanceGroup reads one group and returns the decoded value with the HTTP
// answer that carried it.
func (c Client) GetInstanceGroup(ctx context.Context, region, project, id string, params *k0rdent.GetInstanceGroupParams, editors ...k0rdent.RequestEditorFn) (behavior.Result[Group], error) {
	return behavior.Receive[Group](ctx, c.Policy, http.MethodGet, "getInstanceGroup", http.StatusOK, func(attempt context.Context) (*http.Response, error) {
		return c.Wire.GetInstanceGroup(attempt, region, project, id, params, editors...)
	})
}

// ListInstanceGroups reads one page and refuses a reply without the
// instanceGroups array. A request with no offset, limit, or total-count
// parameter tolerates an omitted array on an empty cursor reply from an older
// server.
func (c Client) ListInstanceGroups(ctx context.Context, region, project string, params *k0rdent.ListInstanceGroupsParams, editors ...k0rdent.RequestEditorFn) (Page, error) {
	legacyCursor := params == nil || (params.Offset == nil && params.Limit == nil && params.IncludeTotal == nil)
	return behavior.CallPage(ctx, c.Policy, "listInstanceGroups", "instanceGroups",
		func(page Page) bool {
			collection := behavior.Page[Group]{
				Items: page.InstanceGroups, Offset: page.Offset, Limit: page.Limit, Total: page.TotalCount, NextToken: page.NextPageToken,
			}
			if legacyCursor && collection.Total != nil && *collection.Total == 0 {
				collection.Total = nil
			}
			return collection.ValidCollection(legacyCursor)
		},
		func(attempt context.Context) (*http.Response, error) {
			return c.Wire.ListInstanceGroups(attempt, region, project, params, editors...)
		}, http.StatusOK)
}
