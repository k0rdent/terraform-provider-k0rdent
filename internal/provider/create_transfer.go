package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func (f createFinish[M]) transfer(ctx context.Context, create convergingCreate, made createdAs, priorReceipt string, recording createRecording) (M, bool) {
	var none M
	state, private, diags := recording.state, recording.private, recording.diags
	p := &objectPin{target: f.target, id: made.id, uid: made.uid, proof: proofFor(create.key.token, priorReceipt)}
	sent := false
	ctx = watchPin(ctx, p)
	ctx = withPermit(ctx, func(ctx context.Context) error {
		current, found, d := f.read(ctx, made.id)
		if !found || d.HasError() || current.scoped().settlement.outcome != settled {
			return errors.New("the claimed object no longer matches or is not settled")
		}
		sent = true
		return nil
	})
	got, claimDiags := f.claim(ctx, made)
	diags.Append(claimDiags...)
	if diags.HasError() {
		create.key.reservation.release(diags)
		return none, false
	}
	receipt := create.key.ownershipReceipt()
	if f.adoptReceipt != nil && receipt != "" {
		if got.scoped().settlement.outcome != settled {
			diags.AddError("The claimed object is not ready", "Verify ownership and wait for settlement before retrying.")
			create.key.reservation.release(diags)
			return none, false
		}
		f.adoptReceipt(ctx, made, receipt, diags)
		if diags.HasError() {
			p.proof = proofFor(create.key.token, priorReceipt)
			f.recoverTransfer(ctx, create, made, sent, recording)
			return none, false
		}
	}
	final, found, d := f.read(ctx, made.id)
	diags.Append(d...)
	if !found || d.HasError() || final.scoped().settlement.outcome != settled {
		f.keepTransfer(ctx, create, made, d.HasError() && keepableState(final.scoped().settlement.name), recording)
		return none, false
	}
	got = final
	pinCreate(ctx, private, made.uid, create.key.token, receipt, diags)
	saveCreatedState(ctx, got, state, private, diags)
	create.key.reservation.record(ctx, private, diags)
	if f.adoptReceipt != nil {
		recordOwnershipReceipt(ctx, private, receipt, diags)
	}
	create.key.reservation.confirm(got.scoped().uid, diags)
	return got, !diags.HasError()
}

func (f createFinish[M]) recoverTransfer(ctx context.Context, create convergingCreate, made createdAs, sent bool, dst createRecording) {
	if sent {
		if live, found, check := f.read(ctx, made.id); !found || check.HasError() {
			f.keepTransfer(ctx, create, made, check.HasError() && keepableState(live.scoped().settlement.name), dst)
			return
		}
	}
	create.key.reservation.release(dst.diags)
}

// keepTransfer records a claim whose receipt change may have landed. Terraform
// taints the row, so after a failed read the errors say how to keep the object.
func (f createFinish[M]) keepTransfer(ctx context.Context, create convergingCreate, made createdAs, failedRead bool, dst createRecording) {
	receipt, diags := create.key.ownershipReceipt(), dst.diags
	diags.Append(recordUnconfirmed(ctx, dst.plan, dst.state, made.id)...)
	setCreatedScope(ctx, f.target, dst.state, diags)
	pinCreate(ctx, dst.private, made.uid, create.key.token, receipt, diags)
	recordOwnershipReceipt(ctx, dst.private, receipt, diags)
	diags.Append(unsettledCreateKey.set(ctx, dst.private, true)...)
	create.key.reservation.record(ctx, dst.private, diags)
	diags.AddError("The receipt change is unconfirmed", "State retains the claimed UID and proposed receipt. Verify ownership and lifecycle before retrying.")
	if failedRead && !watchedPin(ctx).lost.Load() {
		*diags = taintedAfterFailedRead(*diags, create.kind, create.resourceName)
	}
}

type ownershipReceiptTag[B, V any] struct {
	tags  func(*B) *map[string]V
	value V
}

func (tag ownershipReceiptTag[B, V]) rotate(ctx context.Context, kind string, read stateRead[B],
	write func(context.Context, *map[string]V) (*B, *http.Response, []byte, error), ds *diag.Diagnostics) {
	current, d := readObject(ctx, kind, read)
	ds.Append(d...)
	if ds.HasError() {
		return
	}
	if current == nil {
		ds.AddError("Could not record the adopted object's receipt", "The object disappeared before its receipt could be written.")
		return
	}
	tags := withOwnershipReceipt(tag.tags(current), tag.value)
	receipt := ownershipReceipt(tags)
	updated, resp, raw, err := write(confirmBeforeResend(ctx, requireClaimedRead(read)), tags)
	if err != nil || updated == nil {
		addAPIError(ds, apiCall("record the adopted "+kind+"'s receipt"), resp, raw, err)
		return
	}
	// A successful PATCH can echo the request even when the live object
	// has changed. The claimed reader also checks ID, UID and token.
	if p := watchedPin(ctx); p != nil {
		p.proof.Receipt = receiptDigest(receipt)
	}
	live, more := readObject(ctx, kind, read)
	ds.Append(more...)
	if ds.HasError() {
		return
	}
	if live == nil || ownershipReceipt(tag.tags(live)) != receipt || ownershipReceipt(tag.tags(updated)) != receipt {
		ds.AddError("Could not confirm the adopted object's receipt", "The platform did not report the new receipt after updating the object.")
	}
}

func requireClaimedRead[T any](read stateRead[T]) func(context.Context) error {
	return func(ctx context.Context) error {
		got, _, _, err := read(ctx)
		if err == nil && got == nil {
			return errors.New("the claimed object could not be confirmed before resending the update")
		}
		return err
	}
}

type fixedSetting struct {
	at   path.Path
	same bool
}

// refuseDifferentSettings names every fixed setting of a claimed object that
// differs from the configuration.
func refuseDifferentSettings(ds *diag.Diagnostics, kind string, settings ...fixedSetting) {
	for _, s := range settings {
		if !s.same {
			refuseClaimInput(ds, kind, s.at.String(), fmt.Sprintf("The %s has another `%s` than the configuration.", kind, s.at))
		}
	}
}

func sameAsConfigured(want types.String, have *string) bool {
	return want.ValueString() == deref(have)
}
