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

func warnOnConsumerFailures(ctx context.Context, m fileStoreModel, diags *diag.Diagnostics) {
	report := grantReportOf(ctx, m.ConsumerStatus, diags)
	diags.Append(report.failureWarnings()...)
}

func (r grantReport) failureWarnings() diag.Diagnostics {
	var diags diag.Diagnostics
	for _, ref := range sortedKeys(r) {
		cs := r[ref]
		switch filestore.GrantFailureOf(cs.state, cs.reason) {
		case filestore.GrantHasNotFailed:
			continue
		case filestore.GrantMembershipDrifted:
			diags.AddWarning(
				"A consumer's instance group no longer matches its grant",
				fmt.Sprintf("The grant for %q still covers the machines it was written against and "+
					"is still enforced, but the group no longer matches what the entry resolved to.", ref),
			)
		default:
			access := " The store itself is usable; this consumer cannot mount it."
			if cs.enforcement() == filestore.GrantEnforced {
				access = " The store itself is usable. The resolved addresses show that this consumer's grant is still enforced."
			}
			diags.AddWarning(
				"A consumer's grant did not settle",
				redactDiagnosticText(fmt.Sprintf("The grant for %q is `failed`%s.%s", ref,
					stateDetail(nil, cs.reason), access)),
			)
		}
	}
	return diags
}

func plannedConsumers(consumers []keyedConsumer) filestore.ConsumerRequests {
	if consumers == nil {
		return nil
	}
	requests := make(filestore.ConsumerRequests, len(consumers))
	for i, c := range consumers {
		requests[i] = filestore.ConsumerRequest{
			Ref:         c.ref,
			Type:        (*k0rdent.ConsumerType)(optionalString(c.Type)),
			AccessLevel: (*k0rdent.ConsumerAccessLevel)(optionalString(c.AccessLevel)),
			MountPath:   optionalString(c.MountPath),
		}
		if c.Network != nil {
			requests[i].Network = &filestore.ConsumerNetwork{
				Type:       k0rdent.ConsumerNetworkType(c.Network.Type.ValueString()),
				MACAddress: optionalString(c.Network.MacAddress),
				GUID:       optionalString(c.Network.GUID),
			}
		}
	}
	return requests
}

func warnOnDestroyingABoundStore(ctx context.Context, state fileStoreModel, diags *diag.Diagnostics) {
	var ignored diag.Diagnostics
	diags.Append(grantReportOf(ctx, state.ConsumerStatus, &ignored).destroyWarning(state.ID.ValueString())...)
}

func (r grantReport) destroyWarning(storeID string) diag.Diagnostics {
	var held, maybe []string
	for ref, cs := range r {
		line := ref
		if len(cs.addresses) > 0 {
			line = fmt.Sprintf("%s (%s)", ref, strings.Join(cs.addresses, ", "))
		}
		switch cs.enforcement() {
		case filestore.GrantEnforced:
			held = append(held, line)
		case filestore.GrantMayBeEnforced:
			maybe = append(maybe, line)
		}
	}
	if len(held) == 0 && len(maybe) == 0 {
		return nil
	}
	sort.Strings(held)
	sort.Strings(maybe)

	summary := fmt.Sprintf("Destroying %s will cut off %d consumer(s)", storeID, len(held))
	if len(held) == 0 {
		summary = fmt.Sprintf("Destroying %s may cut off %d consumer(s)", storeID, len(maybe))
	}
	var b strings.Builder
	if len(held) > 0 {
		fmt.Fprintf(&b, "These hold an enforced grant on the store as of the last refresh and will "+
			"lose access when it is destroyed:\n\n  %s\n\n", strings.Join(held, "\n  "))
	}
	if len(maybe) > 0 {
		fmt.Fprintf(&b, "These have a grant being applied, which may already be enforced: during a "+
			"routine repair the earlier grant stays in place while the entry reads `creating`:"+
			"\n\n  %s\n\n", strings.Join(maybe, "\n  "))
	}
	b.WriteString("The data on the store goes with it. A store is not recoverable once deleted, so " +
		"if this is a migration rather than a decommission, copy the data first.")
	var diags diag.Diagnostics
	diags.AddWarning(redactDiagnosticText(summary), redactDiagnosticText(b.String()))
	return diags
}
