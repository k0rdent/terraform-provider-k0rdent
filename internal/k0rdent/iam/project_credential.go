package iam

import (
	"context"
	"net/http"
	"strings"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/behavior"
)

type credentialRecordFields k0rdent.CredentialRecord

// CredentialRecord is a project credential with its current material version
// kept as an int64.
type CredentialRecord struct {
	credentialRecordFields

	CurrentVersion int64 `json:"currentVersion"`
}

// Fingerprint returns the material fingerprint, or an empty string when the
// server reported none.
func (c CredentialRecord) Fingerprint() string {
	if c.MaterialAttributes == nil || c.MaterialAttributes.Fingerprint == nil {
		return ""
	}
	return *c.MaterialAttributes.Fingerprint
}

// Revoked reports a credential outside its active or pending state or a
// revocation operation that has not failed.
func (c CredentialRecord) Revoked() bool {
	if c.State != k0rdent.CredentialRecordStateACTIVE && c.State != k0rdent.CredentialRecordStatePENDING {
		return true
	}
	op := c.Operation
	return op != nil && op.Type != nil && op.Status != nil &&
		(*op.Type == k0rdent.CredentialOperationTypeRevocation || *op.Type == k0rdent.CredentialOperationTypeResourcerevocation) &&
		*op.Status != k0rdent.CredentialOperationStatusFailed
}

// GetProjectCredential reads one credential and refuses a reply for another
// credential, a platform credential, or another project or region.
func (c Catalog) GetProjectCredential(ctx context.Context, region, project, id string, edits ...k0rdent.RequestEditorFn) (CredentialRecord, error) {
	const operation = "getProjectCredential"
	answer, err := behavior.Send(ctx, c.Policy, http.MethodGet, operation, func(ctx context.Context) (*http.Response, error) {
		return c.Wire.GetProjectCredential(ctx, region, project, id, edits...)
	})
	if err != nil {
		return CredentialRecord{}, err
	}
	record, err := behavior.Decode[CredentialRecord](answer, operation, http.StatusOK)
	if err != nil {
		return CredentialRecord{}, err
	}
	if !matchesCredential(record, region, project, id) {
		return CredentialRecord{}, k0rdent.NewAPIErrorWithMessage(answer.HTTP, answer.Body, operation, "response identifies a different credential or project scope")
	}
	return record, nil
}

func matchesCredential(record CredentialRecord, region, project, id string) bool {
	if record.Id == nil || *record.Id == "" || *record.Id != id || record.Scope == k0rdent.CredentialRecordScopePlatform {
		return false
	}
	if record.ProjectId != nil && conflicts(*record.ProjectId, project) {
		return false
	}
	if record.Placement == nil {
		return true
	}
	reportedRegion, regional := strings.CutPrefix(*record.Placement, "region:")
	return !regional || !conflicts(reportedRegion, region)
}
