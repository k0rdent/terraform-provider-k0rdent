package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

var createRecordKey = privateKey[createRecord]{"cluster_create", "the cluster create"}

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
	if record, ok := createRecordKey.get(ctx, private); ok && record.UID == held {
		return record
	}
	return createRecord{UID: held}
}

func (r createRecord) save(ctx context.Context, private privateWriter) diag.Diagnostics {
	if r.UID != "" && (r.Execution != "" || r.TokenSent || r.TagDigest != "") {
		return createRecordKey.set(ctx, private, r)
	}
	return createRecordKey.clear(ctx, private)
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

func (r createRecord) matchesToken(token string) bool {
	return r.TagDigest != "" && r.TagDigest == tokenDigest(token)
}

func tokenDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
