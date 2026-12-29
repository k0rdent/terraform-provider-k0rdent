package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

// The store stays `active` after a failed change, so state alone can't show it.
var stoppedChangeKey = privateKey[bool]{"stopped_change", "the file store's failed change"}

func recordStoppedChange(ctx context.Context, private privateWriter, state fileStoreModel) diag.Diagnostics {
	if state.undelivered {
		return stoppedChangeKey.set(ctx, private, true)
	}
	diags := stoppedChangeKey.clear(ctx, private)
	if state.settlement.outcome == settled {
		diags.Append(undeliveredFromKey.clear(ctx, private)...)
	}
	return diags
}

// undeliveredFromKey holds the capacity the store had before an expansion that
// hasn't landed. The store reads back the new capacity at once, so this is the
// only record of the size that's still in force.
var undeliveredFromKey = privateKey[int64]{"undelivered_from", "the capacity before an unfinished expansion"}

// recordUndeliveredFrom judges the store as last read before the change.
// Once an earlier expansion landed, or may have, the size before it could be
// below what the store has, so the capacity just read replaces it.
func recordUndeliveredFrom(ctx context.Context, prior privateState, next privateWriter, observed fileStoreModel, to int64) diag.Diagnostics {
	_, held := undeliveredFromKey.get(ctx, prior)
	landed := observed.settlement.outcome == settled
	from := observed.CapacityGiB.ValueInt64()
	var diags diag.Diagnostics
	mayHaveLanded := landed || len(unfinishedConsumers(ctx, observed, &diags)) > 0
	switch {
	case to > from && (!held || mayHaveLanded):
		diags.Append(undeliveredFromKey.set(ctx, next, from)...)
	case held && landed:
		diags.Append(undeliveredFromKey.clear(ctx, next)...)
	}
	return diags
}

// unfinishedConsumers names the consumers still being added or removed.
func unfinishedConsumers(ctx context.Context, state fileStoreModel, diags *diag.Diagnostics) []string {
	var refs []string
	for ref, grant := range grantReportOf(ctx, state.ConsumerStatus, diags) {
		if grant.unfinished() {
			refs = append(refs, ref)
		}
	}
	sort.Strings(refs)
	return refs
}

// expansionStoppedFrom is the size a stopped expansion started from. While a
// consumer is unfinished it's unknown, because the platform settles capacity
// apart from consumers, so the store may have grown.
func expansionStoppedFrom(ctx context.Context, private privateState, state fileStoreModel, diags *diag.Diagnostics) (int64, bool) {
	from, held := undeliveredFromKey.get(ctx, private)
	if !held || !stoppedChange(ctx, private) || len(unfinishedConsumers(ctx, state, diags)) > 0 {
		return 0, false
	}
	return from, true
}

func addUnknownExpansion(diags *diag.Diagnostics, id string, from, to int64) {
	diags.AddError("The file store's earlier size isn't known", redactDiagnosticText(fmt.Sprintf(
		"`capacity_gib` goes from %d to %d on %q, whose last change failed. The provider doesn't know which size is in force, because this state "+
			"has no record of the size before that change or a consumer's change is unfinished. So the provider can't tell whether this only takes back a failed expansion or shrinks a store "+
			"that holds data. Nothing was sent. Set `capacity_gib` to %d or more, or destroy the store.", from, to, id, from)))
}

// refuseGrownStore rejects a size below the settled store's current capacity.
// The store grew after planning, when the change still appeared to have failed
// or wasn't visible yet.
func refuseGrownStore(now createSettlement, holds, to int64, id string, diags *diag.Diagnostics) bool {
	if now.outcome != settled || !shrinksStore(holds, to) {
		return false
	}
	diags.AddAttributeError(path.Root(nameCapacityGiB), "The file store has grown since the plan", redactDiagnosticText(fmt.Sprintf(
		"The plan sets `capacity_gib` to %d on %q, but the store has settled at %d GiB, and the provider doesn't shrink a settled store. "+
			"Nothing was changed. Set `capacity_gib` to %d or more, then plan again.", to, id, holds, holds)))
	return true
}

// shrinksStore reports whether a store that has holds GiB would lose capacity.
func shrinksStore(holds, to int64) bool { return holds > to }

const (
	smallerTakeover = "The file store is larger than `capacity_gib`"
	// A takeover has no state entry to compare with, so its plan can't show a
	// decrease the way an update's plan does.
	smallerTakeoverWhy = "%q has %d GiB and `capacity_gib` is %d. Recovering a store never lowers its size, " +
		"because the platform doesn't report how much the store holds. Set `capacity_gib` to %d or more. " +
		"To go back from an expansion that keeps failing, import the store first. The plan after that shows the lower size."
)

// refuseShrinkingTakeover rejects a takeover that would lower the store's
// size, even if the store's last change failed.
func refuseShrinkingTakeover(holds, to int64, id string, diags *diag.Diagnostics) bool {
	if !shrinksStore(holds, to) {
		return false
	}
	diags.AddAttributeError(path.Root(nameCapacityGiB), smallerTakeover,
		redactDiagnosticText(fmt.Sprintf(smallerTakeoverWhy+" Nothing was changed.", id, holds, to, holds)))
	return true
}

// warnShrinkingTakeover announces at plan that apply will refuse the takeover.
func warnShrinkingTakeover(holds int64, planned types.Int64, id string, diags *diag.Diagnostics) {
	if planned.IsNull() || planned.IsUnknown() || !shrinksStore(holds, planned.ValueInt64()) {
		return
	}
	diags.AddAttributeWarning(path.Root(nameCapacityGiB), smallerTakeover,
		redactDiagnosticText(fmt.Sprintf("If this plan lists a create for it, apply refuses it. "+smallerTakeoverWhy, id, holds, planned.ValueInt64(), holds)))
}

func stoppedChange(ctx context.Context, private privateState) bool {
	stopped, _ := stoppedChangeKey.get(ctx, private)
	return stopped
}

// unsettledGrants names the consumers a stopped change left unfinished, and why.
func unsettledGrants(fs filestore.FileStore) string {
	var stuck []string
	for ref, status := range fs.ConsumerStatus.ByRef() {
		switch state := stateString(status.State); state {
		case string(k0rdent.FileStoreConsumerStatusStateCreating), string(k0rdent.FileStoreConsumerStatusStateDeleting):
			stuck = append(stuck, fmt.Sprintf("%s is still %s (%s)", ref, state, stateString(status.Reason())))
		}
	}
	if len(stuck) == 0 {
		return ""
	}
	sort.Strings(stuck)
	return ": " + strings.Join(stuck, ", ")
}
