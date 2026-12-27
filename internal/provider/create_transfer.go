package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// takeOver finishes an object that an earlier run created: it sends the changes
// that are still open, reads the object once more, and only then saves a row.
func (f createFinish[M]) takeOver(ctx context.Context, create convergingCreate, made createdAs, recording createRecording) (M, bool) {
	var none M
	state, private, diags := recording.state, recording.private, recording.diags
	if !recording.taken.take(ctx, made.uid, private, diags) {
		addDeletedElsewhere(create.kind, made.id, diags)
		return none, false
	}
	ctx = watchPin(ctx, &objectPin{target: f.target, id: made.id, uid: made.uid})
	ctx = withPermit(ctx, func(ctx context.Context) error {
		current, _, d := f.claimed(ctx, made)
		ready := current.scoped().settlement.outcome == settled || f.repairs != nil && f.repairs(current)
		if d.HasError() || !ready {
			return errors.New("the claimed object no longer matches or is not settled")
		}
		return nil
	})
	if err := f.claimWait(ctx, made); err != nil {
		addClaimProvisionError(diags, create.kind, "The claimed "+create.kind+" did not finish provisioning", err)
		return none, false
	}
	if f.claim != nil {
		diags.Append(f.claim(ctx, made)...)
	}
	if diags.HasError() {
		return none, false
	}
	// The row is exactly what this read showed and the comparison accepted.
	final, differs, d := f.claimed(ctx, made)
	diags.Append(d...)
	if d.HasError() || final.scoped().settlement.outcome != settled {
		stopTakeover(create, diags)
		return none, false
	}
	diags.Append(differs...)
	if differs.HasError() {
		return none, false
	}
	diags.Append(recordUID(ctx, private, made.uid)...)
	saveCreatedState(ctx, final, state, private, diags)
	return final, !diags.HasError()
}

// takeOverNamed takes over an object that a 504 named and no read has shown
// yet. It waits for the object, and then for the proof that it's ours.
func (f createFinish[M]) takeOverNamed(ctx context.Context, create convergingCreate, made createdAs, recording createRecording) (M, bool) {
	var none M
	waitErr := f.wait(ctx, made.id)
	if stillRunning(waitErr) && !failedWhenStopped(waitErr) {
		create.addUnseen(recording.diags, waitErr)
		return none, false
	}
	if made.uid = create.proveAfterWait(ctx, made.id, recording.diags); made.uid == "" {
		return none, false
	}
	if waitErr != nil {
		addClaimProvisionError(recording.diags, create.kind, "The claimed "+create.kind+" did not finish provisioning", waitErr)
		return none, false
	}
	return f.takeOver(ctx, create, made, recording)
}

const takeoverStoppedDetail = "The provider found it by `create_token` or `adopt_uid`, but this apply ended before it had confirmed every setting. " +
	"No state was recorded and nothing was deleted. Apply again with the same create token or `adopt_uid`."

// stopTakeover ends a takeover that didn't finish, and saves no row. Terraform
// taints a row whose create returned an error, and the next apply would delete
// a healthy object. Without a row it finds the object by its token again.
func stopTakeover(create convergingCreate, diags *diag.Diagnostics) {
	diags.AddError(takeoverStoppedSummary(create.kind), redactDiagnosticText(takeoverStoppedDetail+" This is about "+create.at(create.key.id)+"."))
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

// fixedSetting is a setting the API can't change after the create.
type fixedSetting struct {
	at   path.Path
	same bool
}

// refuseDifferentSettings names every fixed setting of a claimed object that
// differs from the configuration.
func refuseDifferentSettings(ds *diag.Diagnostics, kind string, settings ...fixedSetting) {
	for _, s := range settings {
		if !s.same {
			refuseClaimInput(ds, kind, s.at, fmt.Sprintf("The %s has another `%s` than the configuration.", kind, s.at))
		}
	}
}

func sameAsConfigured(want types.String, have *string) bool {
	return want.ValueString() == deref(have)
}
