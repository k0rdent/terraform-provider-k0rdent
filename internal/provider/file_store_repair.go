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
	return stoppedChangeKey.clear(ctx, private)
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
