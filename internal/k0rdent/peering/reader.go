package peering

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

// Reader runs the shared VPC peering reads. Wire carries the transport and
// Policy decides which failures are retried.
type Reader struct {
	Wire   k0rdent.ClientInterface
	Policy behavior.RetryPolicy
}

// GetVPCPeering preserves the complete HTTP refusal for caller diagnostics.
func (r Reader) GetVPCPeering(ctx context.Context, local vpcref.Reference, id string, edits ...k0rdent.RequestEditorFn) (*k0rdent.VPCPeering, behavior.Response, error) {
	const operation = "getVPCPeering"
	answer, err := behavior.Exchange(ctx, r.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.GetVPCPeering(ctx, local.Region, local.Project, local.ID, id, edits...)
	})
	if err != nil {
		return nil, answer, err
	}
	row, err := behavior.Decode[k0rdent.VPCPeering](answer, operation, http.StatusOK)
	if err != nil {
		return nil, behavior.Response{}, err
	}
	if reported := row.Id; reported != nil && *reported != "" && *reported != id {
		return nil, behavior.Response{}, readError(answer, operation, "response identifies a different VPC peering")
	}
	if !belongsTo(row, local) {
		return nil, behavior.Response{}, readError(answer, operation, "response identifies a peering on another local VPC")
	}
	return &row, answer, nil
}

// ListPage reads one page and refuses a row reported under another local VPC.
func (r Reader) ListPage(ctx context.Context, local vpcref.Reference, params *k0rdent.ListVPCPeeringsParams, edits ...k0rdent.RequestEditorFn) (k0rdent.VPCPeeringPage, behavior.Response, error) {
	answer, err := behavior.Exchange(ctx, r.Policy, http.MethodGet, ListOperation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.ListVPCPeerings(ctx, local.Region, local.Project, local.ID, params, edits...)
	})
	if err != nil {
		return k0rdent.VPCPeeringPage{}, answer, err
	}
	page, err := DecodeListPage(answer)
	if err != nil {
		return k0rdent.VPCPeeringPage{}, behavior.Response{}, err
	}
	for _, row := range page.Peerings {
		if !belongsTo(row, local) {
			return k0rdent.VPCPeeringPage{}, behavior.Response{}, readError(answer, ListOperation, "response identifies a peering on another local VPC")
		}
	}
	return page, answer, nil
}

func belongsTo(row k0rdent.VPCPeering, local vpcref.Reference) bool {
	if row.Region != nil && *row.Region != "" && *row.Region != local.Region {
		return false
	}
	if row.ProjectId != nil && *row.ProjectId != "" && *row.ProjectId != local.Project {
		return false
	}
	if row.LocalVpc != nil && *row.LocalVpc != "" {
		if parent, known := vpcref.ResolveReference(local.Region, local.Project, *row.LocalVpc); known {
			return parent == local
		}
	}
	return true
}

func readError(answer behavior.Response, operation, message string) *k0rdent.APIError {
	failure := k0rdent.NewAPIErrorForOperation(answer.HTTP, answer.Body, operation)
	failure.Message = message
	return failure
}
