package peering

import (
	"context"
	"net/http"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/vpcref"
)

const createOperation = "createVPCPeering"

// CreateIdentityError reports a create reply that describes a peering other
// than the one requested. It carries the HTTP answer through the embedded API
// error.
type CreateIdentityError struct{ *k0rdent.APIError }

// Unwrap returns the API error so callers can match it with errors.As.
func (e *CreateIdentityError) Unwrap() error { return e.APIError }

// CreateChecked creates a peering on the local VPC and verifies the reply. It
// returns a CreateIdentityError when the created peering belongs elsewhere or
// reports a different remote VPC than the request named.
func (r Reader) CreateChecked(ctx context.Context, local vpcref.Reference, body k0rdent.VPCPeeringCreateRequest, edits ...k0rdent.RequestEditorFn) (k0rdent.VPCPeering, error) {
	answer, err := r.SendCreate(ctx, local, body, edits...)
	if err != nil {
		return k0rdent.VPCPeering{}, err
	}
	return DecodeCreate(answer, local, body)
}

// SendCreate sends one create request for a peering on the local VPC and
// returns the raw answer without reading the body. Callers that need the
// created peering decode the answer themselves.
func (r Reader) SendCreate(ctx context.Context, local vpcref.Reference, body k0rdent.VPCPeeringCreateRequest, edits ...k0rdent.RequestEditorFn) (behavior.Response, error) {
	return behavior.Exchange(ctx, r.Policy, http.MethodPost, createOperation, func(ctx context.Context) (*http.Response, error) {
		return r.Wire.CreateVPCPeering(ctx, local.Region, local.Project, local.ID, body, edits...)
	})
}

// DecodeCreate checks local VPC ownership and compares any requested identity.
func DecodeCreate(answer behavior.Response, local vpcref.Reference, requested k0rdent.VPCPeeringCreateRequest) (k0rdent.VPCPeering, error) {
	row, err := behavior.Decode[k0rdent.VPCPeering](answer, createOperation, http.StatusCreated)
	if err != nil {
		return k0rdent.VPCPeering{}, err
	}
	var message string
	id := requested.Id
	switch {
	case !belongsTo(row, local):
		message = "response identifies a peering on another local VPC"
	case id != nil && *id != "" && row.Id != nil && *row.Id != "" && *row.Id != *id:
		message = "response identifies a different VPC peering"
	default:
		if err := checkCreateRemote(answer, local, requested.RemoteVpc, row.RemoteVpc); err != nil {
			return k0rdent.VPCPeering{}, err
		}
		return row, nil
	}
	return k0rdent.VPCPeering{}, &CreateIdentityError{APIError: k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, createOperation, message)}
}

func checkCreateRemote(answer behavior.Response, local vpcref.Reference, requested string, reported *string) error {
	if !RemoteVPCConflicts(local, requested, reported) {
		return nil
	}
	return &CreateIdentityError{APIError: k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, createOperation, "response identifies a peering with another remote VPC")}
}

// RemoteVPCConflicts reports whether the response identifies a different remote VPC.
func RemoteVPCConflicts(local vpcref.Reference, requested string, reported *string) bool {
	if reported == nil || *reported == "" {
		return false
	}
	want, known := vpcref.ResolveReference(local.Region, local.Project, requested)
	if !known {
		return false
	}
	// An older reply may identify the remote VPC by ID alone.
	got, known := vpcref.ResolveReference(want.Region, want.Project, *reported)
	return known && want != got
}
