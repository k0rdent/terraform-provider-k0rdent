package provider

import (
	"context"
	"encoding/json"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const createRecordKey = "cluster_create"

// A completion distinguishes a settled failure from a pending execution.
// Private state keeps the tag's digest, never the configured token.
type createRecord struct {
	UID         string    `json:"uid"`
	Execution   string    `json:"execution,omitempty"`
	CompletedAt time.Time `json:"completedAt,omitzero"`
	TokenSent   bool      `json:"tokenSent,omitempty"`
	TagDigest   string    `json:"tagDigest,omitempty"`
}

func loadCreateRecord(ctx context.Context, private privateState, held string) createRecord {
	if held == "" {
		return createRecord{}
	}
	raw, ds := private.GetKey(ctx, createRecordKey)
	var record createRecord
	if ds.HasError() || json.Unmarshal(raw, &record) != nil || record.UID != held {
		return createRecord{UID: held}
	}
	return record
}

func (r createRecord) save(ctx context.Context, private privateWriter) diag.Diagnostics {
	var raw []byte
	if r.UID != "" && (r.Execution != "" || r.TokenSent || r.TagDigest != "") {
		var err error
		raw, err = json.Marshal(r)
		if err != nil {
			return diag.Diagnostics{diag.NewErrorDiagnostic("Could not record the cluster create", err.Error())}
		}
	}
	return private.SetKey(ctx, createRecordKey, raw)
}

func (r createRecord) pending() bool {
	return r.UID != "" && r.Execution != "" && r.CompletedAt.IsZero()
}

func (r createRecord) failed() bool {
	return r.UID != "" && r.Execution != "" && !r.CompletedAt.IsZero()
}

func (r createRecord) matches(now clusterNow) bool {
	return r.failed() && now.found && now.uid == r.UID && r.matchesOperation(now)
}

func (r createRecord) matchesOperation(now clusterNow) bool {
	return now.state == k0rdent.ClusterStateFailed && now.execution == r.Execution &&
		now.completed.Equal(r.CompletedAt) && now.status == k0rdent.OperationStatusFailed &&
		now.reason != string(k0rdent.StateReasonCANCELLED)
}

func (r *createRecord) forgetFailure() {
	if r.failed() {
		r.Execution, r.CompletedAt = "", time.Time{}
	}
}

func (r *createRecord) observeTag(uid, token string) {
	if uid != "" && r.UID == uid {
		r.TagDigest = tokenDigest(token)
	}
}

func (r createRecord) recoversUnattended(onCreateTimeout types.String) bool {
	return onCreateTimeout.ValueString() == createTimeoutKeeps || r.TokenSent
}
