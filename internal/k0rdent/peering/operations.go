// Package peering shares VPC peering operations.
package peering

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

// ErrPageLimit reports that a list needed more pages than the caller allowed.
var ErrPageLimit = errors.New("the peering list exceeded its page limit")

// Operations runs the shared VPC peering reads and writes. The embedded Reader
// carries the wire client and retry policy.
type Operations struct {
	Reader
}

// FromClient builds Operations that send through wire and retry according to
// policy.
func FromClient(wire k0rdent.ClientInterface, policy behavior.RetryPolicy) Operations {
	return Operations{Reader: Reader{Wire: wire, Policy: policy}}
}

// ListVPCPeerings reads a complete list under a local VPC within the page
// budget. A failed page returns its HTTP answer for caller diagnostics.
func (r Operations) ListVPCPeerings(ctx context.Context, local vpcref.Reference, pageSize, maxPages int) ([]k0rdent.VPCPeering, behavior.Response, error) {
	var failed behavior.Response
	items := ListItems(ctx, &k0rdent.ListVPCPeeringsParams{PageSize: &pageSize}, behavior.PageBudgetForLocalLimit(maxPages), func(ctx context.Context, query *k0rdent.ListVPCPeeringsParams) (k0rdent.VPCPeeringPage, error) {
		if maxPages <= 0 {
			return k0rdent.VPCPeeringPage{}, ErrPageLimit
		}
		maxPages--
		page, answer, err := r.ListPage(ctx, local, query)
		if err != nil {
			failed = answer
		}
		return page, err
	})

	rows, err := behavior.CollectItems(items)
	return rows, failed, err
}

// CreateReceipt gives Terraform the HTTP answer, the reported identity, and
// any remote VPC discrepancy to report once the local peering is read back.
type CreateReceipt struct {
	Answer        behavior.Response
	ID            string
	UID           *uuid.UUID
	RemoteWarning error
}

// CreateVPCPeering sends one request. An unreadable JSON success leaves the
// receipt empty so the integration can reconcile the write by its requested ID.
func (r Operations) CreateVPCPeering(ctx context.Context, region, project, vpc string, body k0rdent.VPCPeeringCreateRequest) (CreateReceipt, error) {
	local := vpcref.Reference{Region: region, Project: project, ID: vpc}
	answer, err := r.SendCreate(ctx, local, body)
	receipt := CreateReceipt{Answer: answer}
	if err != nil {
		return receipt, err
	}
	// Older responses may acknowledge the write without a JSON receipt.
	if answer.HTTP.StatusCode != http.StatusCreated || !strings.Contains(answer.HTTP.Header.Get("Content-Type"), "json") {
		return receipt, nil
	}
	observed, err := DecodeCreate(answer, local, k0rdent.VPCPeeringCreateRequest{})
	if err != nil {
		return CreateReceipt{}, err
	}
	if observed.Id != nil {
		receipt.ID = *observed.Id
	}
	receipt.UID = observed.Uid
	receipt.RemoteWarning = checkCreateRemote(answer, local, body.RemoteVpc, observed.RemoteVpc)
	return receipt, nil
}

// DeleteVPCPeering deletes one peering and returns the HTTP answer so the
// caller can apply its own absence policy.
func (r Operations) DeleteVPCPeering(ctx context.Context, region, project, vpc, id string) (behavior.Response, error) {
	return behavior.Exchange(ctx, r.Policy, http.MethodDelete, "deleteVPCPeering", func(ctx context.Context) (*http.Response, error) {
		return r.Wire.DeleteVPCPeering(ctx, region, project, vpc, id)
	})
}
