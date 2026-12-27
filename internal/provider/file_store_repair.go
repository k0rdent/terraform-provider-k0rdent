package provider

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"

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

// refuseGrownStore refuses a size below that of a settled store. The plan was
// made while a change was failed or not yet visible, and the store grew since.
func refuseGrownStore(now createSettlement, holds, to int64, id string, diags *diag.Diagnostics) bool {
	if now.outcome != settled || holds <= to {
		return false
	}
	diags.AddAttributeError(path.Root(nameCapacityGiB), "The file store has grown since the plan", redactDiagnosticText(fmt.Sprintf(
		"The plan sets `capacity_gib` to %d on %q, but the store has settled at %d GiB, and the provider doesn't shrink a settled store. "+
			"Nothing was changed. Set `capacity_gib` to %d or more, then plan again.", to, id, holds, holds)))
	return true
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
