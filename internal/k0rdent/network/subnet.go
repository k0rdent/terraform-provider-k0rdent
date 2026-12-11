package network

import (
	"bytes"
	"context"
	"io"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/subnet"
)

// Subnet is the subnet package's subnet, re-exported for network callers.
type Subnet = subnet.Subnet

// SubnetPage is the subnet package's page type, re-exported for network callers.
type SubnetPage = subnet.Page

// CreateSubnet creates a subnet under a network and returns the decoded subnet
// with the HTTP answer. A refusal is read again through the legacy parser, and
// the error returned comes from that parse.
func (c Client) CreateSubnet(ctx context.Context, region, project, networkID string, body k0rdent.SubnetCreateRequest) (Response[Subnet], error) {
	receipt, err := subnet.FromClient(c.wire, c.policy).CreateSubnet(ctx, region, project, networkID, body)
	return subnetResponse(receipt, err, http.StatusCreated, k0rdent.ParseCreateSubnetResponse)
}

// GetSubnet reads one subnet and returns the decoded subnet with the HTTP
// answer.
func (c Client) GetSubnet(ctx context.Context, region, project, networkID, id string) (Response[Subnet], error) {
	receipt, err := subnet.FromClient(c.wire, c.policy).GetSubnet(ctx, region, project, networkID, id)
	return subnetResponse(receipt, err, http.StatusOK, k0rdent.ParseGetSubnetResponse)
}

// ListSubnets reads one page of subnets for a network and returns the decoded
// page with the HTTP answer.
func (c Client) ListSubnets(ctx context.Context, region, project, networkID string, params *k0rdent.ListSubnetsParams) (Response[SubnetPage], error) {
	receipt, err := subnet.FromClient(c.wire, c.policy).ListSubnets(ctx, region, project, networkID, params)
	return subnetResponse(receipt, err, http.StatusOK, k0rdent.ParseListSubnetsResponse)
}

// DeleteSubnet sends the delete and returns the HTTP answer with any refusal
// error.
func (c Client) DeleteSubnet(ctx context.Context, region, project, networkID, id string) (behavior.Response, error) {
	return subnet.FromClient(c.wire, c.policy).DeleteSubnet(ctx, region, project, networkID, id)
}

func subnetResponse[T, Legacy any](receipt subnet.Receipt[T], err error, status int, parseFailure func(*http.Response) (Legacy, error)) (Response[T], error) {
	result, err := projectNetworkResponse(receipt.Answer, receipt.Value, err, status)
	if err != nil || result.http == nil || result.http.StatusCode < http.StatusBadRequest {
		return result, err
	}
	// Terraform distinguishes a refusal with an unreadable legacy envelope from an API error.
	replay := *result.http
	replay.Body = io.NopCloser(bytes.NewReader(result.raw))
	_, err = parseFailure(&replay)
	return result, err
}
