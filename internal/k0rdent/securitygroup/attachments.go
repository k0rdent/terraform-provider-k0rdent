package securitygroup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

// Attachments is the list of resources that hold a security group. Decoding
// rejects a reply that omits the array.
type Attachments k0rdent.SecurityGroupAttachments

// ListSecurityGroupAttachments reads the holders of one security group. It
// returns a decode error when the reply omits the attachments array.
func (c Client) ListSecurityGroupAttachments(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (Attachments, error) {
	return behavior.Call[Attachments](ctx, c.policy, http.MethodGet, "listSecurityGroupAttachments",
		func(ctx context.Context) (*http.Response, error) {
			return c.wire.ListSecurityGroupAttachments(ctx, region, project, id, edits...)
		}, http.StatusOK)
}

// UnmarshalJSON requires the attachment list even when no holders are present.
func (a *Attachments) UnmarshalJSON(data []byte) error {
	var reply k0rdent.SecurityGroupAttachments
	if err := json.Unmarshal(data, &reply); err != nil {
		return err
	}
	if reply.Attachments == nil {
		return errors.New("response is missing required array attachments")
	}
	*a = Attachments(reply)
	return nil
}

// HeldOnlyByVPCs reports whether all observed holders are among the given
// VPCs. An explicit empty list qualifies because a VPC in teardown can be
// absent from the list. A missing list provides no observation.
func (a Attachments) HeldOnlyByVPCs(ids []string) bool {
	if a.Attachments == nil || len(ids) == 0 {
		return false
	}
	for _, holder := range a.Attachments {
		if holder.Kind != k0rdent.SecurityGroupAttachmentKindVpc || !slices.Contains(ids, holder.Id) {
			return false
		}
	}
	return true
}

// HasFailedHolder reports whether any holder of the group is in the failed
// state, which usually means the group cannot be deleted yet.
func (a Attachments) HasFailedHolder() bool {
	return slices.ContainsFunc(a.Attachments, func(holder k0rdent.SecurityGroupAttachment) bool {
		return holder.State == "failed"
	})
}
