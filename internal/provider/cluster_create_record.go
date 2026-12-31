package provider

import (
	"cmp"
	"context"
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
	Cancelled   bool      `json:"cancelled,omitempty"`
	TokenSent   bool      `json:"tokenSent,omitempty"`
	// TagDigest is the token the last read showed, whoever wrote it.
	TagDigest string `json:"tagDigest,omitempty"`
	// PendingGeneratedDigest is the generated tag a verified create sent
	// when its readback showed no tag. The first nonempty tag resolves it.
	PendingGeneratedDigest string `json:"pendingGeneratedDigest,omitempty"`
	// OwnDigest is the configured token this row last wrote or proved, and
	// SentDigest one whose write may have landed without a confirmation.
	OwnDigest  string `json:"ownDigest,omitempty"`
	SentDigest string `json:"sentDigest,omitempty"`
	// Tokenless records a create without a configured token, a UID takeover
	// without a configured token and with an empty or current generated tag,
	// or an untagged import. It applies only while TagDigest stays the same.
	Tokenless bool `json:"tokenless,omitempty"`
}

func tokenlessClusterTag(token string) bool {
	return token == "" || currentGeneratedToken(token)
}

// ownedTokenOf prefers evidence that survives taint. For older state, a
// tokenless record's digest counts only while it still has its original tag.
func ownedTokenOf(state clusterModel, record createRecord) string {
	owned := cmp.Or(record.OwnDigest, state.OwnedCreateTokenDigest.ValueString())
	if record.Tokenless && record.OwnDigest == "" {
		return cmp.Or(owned, record.TagDigest)
	}
	return owned
}

func legacyOwnedTokenDigest(token, previous string) string {
	// v0.1.0 saved no token digest, but an upgrade without refresh can
	// already have seen a tag. Only a compatible, unchanged tag can count.
	digest := tokenDigest(token)
	if madeUpTokenBy(token) == "" || previous != "" && digest != previous {
		return tokenDigest("")
	}
	return digest
}

func loadCreateRecord(ctx context.Context, private privateState, held string) createRecord {
	if held == "" {
		return createRecord{}
	}
	if record, ok := createRecordKey.get(ctx, private); ok && record.UID == held {
		return record
	}
	return legacyCreateRecord(ctx, private, held)
}

var (
	legacyFailedCreateKey  = privateKey[createRecord]{"failed_create", "the legacy failed create"}
	legacyPendingCreateKey = privateKey[createRecord]{"pending_create", "the legacy pending create"}
	legacyCreateTokenKey   = privateKey[bool]{"token_create", "the legacy create token marker"}
	legacyCreateTagKey     = privateKey[string]{"create_token_tag", "the legacy create token tag"}
)

func legacyCreateRecord(ctx context.Context, private privateState, held string) createRecord {
	record := createRecord{UID: held}
	if failed, ok := legacyFailedCreateKey.get(ctx, private); ok && failed.UID == held {
		record.Execution, record.CompletedAt = failed.Execution, failed.CompletedAt
	} else if pending, ok := legacyPendingCreateKey.get(ctx, private); ok && pending.UID == held {
		record.Execution = pending.Execution
	}
	if sent, ok := legacyCreateTokenKey.get(ctx, private); ok {
		record.TokenSent = sent
	}
	if digest, ok := legacyCreateTagKey.get(ctx, private); ok {
		record.TagDigest = digest
	}
	return record
}

// An unreadable private state counts as holding legacy keys.
func holdsLegacyCreateKeys(ctx context.Context, private privateWriter) bool {
	held, ok := private.(privateState)
	if !ok || absent(held) {
		return !ok
	}
	for _, name := range []string{
		legacyFailedCreateKey.name, legacyPendingCreateKey.name,
		legacyCreateTokenKey.name, legacyCreateTagKey.name,
	} {
		if raw, diags := held.GetKey(ctx, name); diags.HasError() || len(raw) > 0 {
			return true
		}
	}
	return false
}

// recoverLegacyCreateRecord fills a partial migration only when the live
// failed operation confirms the legacy record's UID, execution and completion.
func recoverLegacyCreateRecord(ctx context.Context, private privateState, record createRecord, now clusterNow) createRecord {
	if record.UID != now.uid || (record.Execution != "" && record.Execution != now.execution) {
		return record
	}
	legacy := legacyCreateRecord(ctx, private, record.UID)
	if legacy.pending() {
		legacy.end(now)
	}
	if !legacy.failed() || !legacy.matchesOperation(now) {
		return record
	}
	if record.Execution == "" {
		record.Execution = legacy.Execution
	}
	if record.CompletedAt.IsZero() {
		record.CompletedAt, record.Cancelled = legacy.CompletedAt, legacy.Cancelled
	}
	record.TokenSent = record.TokenSent || legacy.TokenSent
	if record.TagDigest == "" {
		record.TagDigest = legacy.TagDigest
	}
	return record
}

// A partial migration can leave the execution only in the legacy key.
// Use it to retire stale evidence, never to authorize replacement.
func (r createRecord) executionForSuccess(ctx context.Context, prior privateState) string {
	if r.Execution != "" || r.UID == "" {
		return r.Execution
	}
	return legacyCreateRecord(ctx, prior, r.UID).Execution
}

func (r createRecord) saveRead(ctx context.Context, prior privateState, private privateWriter, now clusterNow, token string) diag.Diagnostics {
	r.UID = now.uid
	current := recoverLegacyCreateRecord(ctx, prior, r, now)
	current.observeTag(now.uid, token)
	if now.confirmsCreate(r.UID, r.executionForSuccess(ctx, prior)) {
		return current.saveSuccess(ctx, private)
	}
	if now.state == k0rdent.ClusterStateActive {
		current.forgetFailure()
	}
	diags := current.save(ctx, private)
	if !diags.HasError() && !r.failed() && current.failed() {
		diags.Append(legacyPendingCreateKey.clear(ctx, private)...)
		diags.Append(legacyFailedCreateKey.clear(ctx, private)...)
	}
	return diags
}

func (r createRecord) saveSuccess(ctx context.Context, private privateWriter) diag.Diagnostics {
	r.forget()
	diags := r.save(ctx, private)
	if !diags.HasError() {
		diags.Append(legacyPendingCreateKey.clear(ctx, private)...)
		diags.Append(legacyFailedCreateKey.clear(ctx, private)...)
	}
	return diags
}

func (r createRecord) save(ctx context.Context, private privateWriter) diag.Diagnostics {
	hasContent := r.Execution != "" || r.TokenSent || r.Tokenless || r.TagDigest != ""
	// A UID-only record blocks the fallback to stale legacy keys.
	if r.UID != "" && (hasContent || holdsLegacyCreateKeys(ctx, private)) {
		return createRecordKey.set(ctx, private, r)
	}
	return createRecordKey.clear(ctx, private)
}

// An active cluster can have another operation in progress. Only success
// of the original execution rules out a delayed failure of that create.
func (now clusterNow) confirmsCreate(uid, execution string) bool {
	sameCluster := now.found && uid != "" && now.uid == uid
	if !sameCluster {
		return false
	}
	sameExecution := execution != "" && now.execution == execution
	return sameExecution && now.state == k0rdent.ClusterStateActive && now.status == k0rdent.OperationStatusSucceeded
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
	sameEnd := now.completed.Equal(r.CompletedAt) && now.cancelled() == r.Cancelled
	return now.endedFailed() && now.execution == r.Execution && sameEnd
}

// end records how the create's operation ended.
func (r *createRecord) end(now clusterNow) {
	r.CompletedAt, r.Cancelled = now.completed, now.cancelled()
}

func (r *createRecord) forget() {
	r.Execution, r.CompletedAt, r.Cancelled = "", time.Time{}, false
}

func (r *createRecord) forgetFailure() {
	if r.failed() {
		r.forget()
	}
}

func (r *createRecord) observeTag(uid, token string) {
	if uid != "" && r.UID == uid {
		digest := tokenDigest(token)
		if r.TagDigest != "" && r.TagDigest != digest && r.PendingGeneratedDigest != digest {
			r.Tokenless = false
		}
		if token != "" {
			r.PendingGeneratedDigest = ""
		}
		r.TagDigest = digest
	}
}

func (r *createRecord) observeOwnToken(uid, token string) {
	r.observeTag(uid, token)
	if uid != "" && r.UID == uid && token != "" {
		r.OwnDigest, r.SentDigest = tokenDigest(token), ""
	}
}

// carriesAnother reports that the last read showed a token other than the ones
// this row wrote. A row that wrote none, and a removed tag, prove nothing.
func (r createRecord) carriesAnother() bool {
	if r.OwnDigest == "" || r.TagDigest == "" || r.TagDigest == tokenDigest("") {
		return false
	}
	return r.TagDigest != r.OwnDigest && r.TagDigest != r.SentDigest
}

func (r createRecord) recoversUnattended(onCreateTimeout types.String) bool {
	return onCreateTimeout.ValueString() == createTimeoutKeeps || r.TokenSent
}
