package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"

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

func recordUndeliveredFrom(ctx context.Context, prior privateState, next privateWriter, from, to int64) diag.Diagnostics {
	if _, held := undeliveredFromKey.get(ctx, prior); held || to <= from {
		return nil
	}
	return undeliveredFromKey.set(ctx, next, from)
}

// expansionStoppedFrom is the size a stopped expansion started from. While a
// consumer is unfinished it's unknown, because the platform settles capacity
// apart from consumers, so the store may have grown.
func expansionStoppedFrom(ctx context.Context, private privateState, state fileStoreModel, diags *diag.Diagnostics) (int64, bool) {
	from, held := undeliveredFromKey.get(ctx, private)
	if !held || !stoppedChange(ctx, private) {
		return 0, false
	}
	for _, grant := range grantReportOf(ctx, state.ConsumerStatus, diags) {
		if grant.unfinished() {
			return 0, false
		}
	}
	return from, true
}

func addUnknownExpansion(diags *diag.Diagnostics, id string, from, to int64) {
	diags.AddError("The file store's earlier size isn't known", redactDiagnosticText(fmt.Sprintf(
		"`capacity_gib` goes from %d to %d on %q, whose last change failed. The provider doesn't know which size is in force, because this state "+
			"has no record of the size before that change or a consumer's change is unfinished. So the provider can't tell whether this only takes back a failed expansion or shrinks a store "+
			"that holds data. Nothing was sent. Set `capacity_gib` to %d or more, or destroy the store.", from, to, id, from)))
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
