package network

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/securitygroup"
)

// CreateSecurityGroup creates a group under the network client and keeps the
// HTTP answer and body, decoding the body only for a JSON 201 reply.
func (c Client) CreateSecurityGroup(ctx context.Context, region, project string, request securitygroup.CreateRequest) (Response[securitygroup.Group], error) {
	receipt, err := securitygroup.FromClient(c.wire, c.policy).CreateSecurityGroup(ctx, region, project, request)
	return projectNetworkResponse(receipt.Answer, receipt.Group, err, http.StatusCreated)
}

// GetSecurityGroup reads one group and keeps the HTTP answer and body, decoding
// the body only for a JSON 200 reply.
func (c Client) GetSecurityGroup(ctx context.Context, region, project, id string) (Response[securitygroup.Group], error) {
	receipt, err := securitygroup.FromClient(c.wire, c.policy).GetSecurityGroup(ctx, region, project, id)
	return projectNetworkResponse(receipt.Answer, receipt.Group, err, http.StatusOK)
}

// ListSecurityGroups reads one page and accepts sparse summaries and an omitted
// empty array from older servers.
func (c Client) ListSecurityGroups(ctx context.Context, region, project string, params *k0rdent.ListSecurityGroupsParams) (securitygroup.Page, error) {
	return securitygroup.FromClient(c.wire, c.policy).ListPage(ctx, false, region, project, params)
}

// ListSecurityGroupAttachments reads the holders of one group and refuses a
// reply without the attachments array.
func (c Client) ListSecurityGroupAttachments(ctx context.Context, region, project, id string) (securitygroup.Attachments, error) {
	return securitygroup.FromClient(c.wire, c.policy).ListSecurityGroupAttachments(ctx, region, project, id)
}

// ListSecurityGroupsEffective reads the groups that apply to one object and
// keeps the HTTP answer and body.
func (c Client) ListSecurityGroupsEffective(ctx context.Context, region, project string, params *k0rdent.ListSecurityGroupsEffectiveParams) (Response[securitygroup.Effective], error) {
	report, answer, err := securitygroup.FromClient(c.wire, c.policy).ListSecurityGroupsEffective(ctx, region, project, params)
	return projectNetworkResponse(answer, report, err, http.StatusOK)
}

// UpdateSecurityGroup sends the update and keeps the HTTP answer and body,
// decoding the body only for a JSON 200 reply.
func (c Client) UpdateSecurityGroup(ctx context.Context, region, project, id string, request securitygroup.UpdateRequest) (Response[securitygroup.Group], error) {
	receipt, err := securitygroup.FromClient(c.wire, c.policy).UpdateSecurityGroup(ctx, region, project, id, request)
	return projectNetworkResponse(receipt.Answer, receipt.Group, err, http.StatusOK)
}

// DeleteSecurityGroup sends the delete and returns the HTTP answer with any
// refusal error.
func (c Client) DeleteSecurityGroup(ctx context.Context, region, project, id string) (Response[struct{}], error) {
	return networkHTTPAnswer[struct{}](securitygroup.FromClient(c.wire, c.policy).DeleteSecurityGroup(ctx, region, project, id))
}
