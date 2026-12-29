package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/filestore"
)

type grantStatus struct {
	state  string
	reason string

	addresses []string
}

func (g grantStatus) enforcement() filestore.GrantEnforcement {
	return filestore.GrantEnforcementOf(g.state, g.reason, len(g.addresses) > 0)
}

// unfinished reports a consumer still being added or removed.
func (g grantStatus) unfinished() bool {
	return g.state == string(k0rdent.FileStoreConsumerStatusStateCreating) || g.state == string(k0rdent.FileStoreConsumerStatusStateDeleting)
}

type grantReport map[string]grantStatus

func (g grantStatus) addressKey() string {
	addrs := append([]string(nil), g.addresses...)
	sort.Strings(addrs)
	return strings.Join(addrs, ",")
}

func grantReportOf(ctx context.Context, statuses types.Map, diags *diag.Diagnostics) grantReport {
	if statuses.IsNull() || statuses.IsUnknown() {
		return nil
	}
	var observed map[string]fileStoreConsumerStatusModel
	if d := statuses.ElementsAs(ctx, &observed, false); d.HasError() {
		diags.Append(d...)
		return nil
	}
	out := make(grantReport, len(observed))
	for ref, cs := range observed {
		var addrs []string
		if !cs.ResolvedAddresses.IsNull() && !cs.ResolvedAddresses.IsUnknown() {
			diags.Append(cs.ResolvedAddresses.ElementsAs(ctx, &addrs, false)...)
		}
		sort.Strings(addrs)
		out[ref] = grantStatus{state: cs.State.ValueString(), reason: cs.StateReason.ValueString(), addresses: addrs}
	}
	return out
}

func configuredRefs(consumers types.Map) []string {
	if consumers.IsNull() || consumers.IsUnknown() {
		return nil
	}
	return sortedKeys(consumers.Elements())
}

type grantVerdicts struct {
	resend []string

	held []string

	ungrantable []string
}

func judgeGrants(report grantReport, configured []string, refused refusedResends) grantVerdicts {
	wanted := make(map[string]bool, len(configured))
	for _, ref := range configured {
		wanted[ref] = true
	}
	var v grantVerdicts
	for _, ref := range sortedKeys(report) {
		cs := report[ref]
		if !wanted[ref] {
			continue
		}
		switch filestore.GrantFailureOf(cs.state, cs.reason) {
		case filestore.GrantNoLongerGrantable:
			v.ungrantable = append(v.ungrantable, ref)
		case filestore.GrantMembershipDrifted:
			if seen, ok := refused[ref]; ok && seen == cs.addressKey() {
				v.held = append(v.held, ref)
				continue
			}
			v.resend = append(v.resend, ref)
		}
	}
	return v
}

func (v grantVerdicts) planDiagnostics(replacing bool) diag.Diagnostics {
	var diags diag.Diagnostics
	for _, ref := range v.held {
		diags.AddAttributeWarning(path.Root("consumers").AtMapKey(ref),
			"A consumer group cannot be resolved again yet",
			fmt.Sprintf("The instance group %q no longer matches its grant and the platform refused "+
				"to resolve it again. Its grant still covers the machines it was written against. "+
				"This plan does not propose the re-send again until the platform's report changes.", ref))
	}
	// Refused only here: `terraform destroy` plans too, and Update refuses before it sends.
	if replacing {
		diags.Append(ungrantableGroupErrors(v.ungrantable)...)
		return diags
	}
	for _, ref := range v.ungrantable {
		diags.AddAttributeWarning(path.Root("consumers").AtMapKey(ref), ungrantableSummary,
			ungrantableReason(ref)+" It can't be granted again. Remove the entry, or point it at the group "+
				"that should hold the access. Until then, an apply that changes this file store in place "+
				"fails without changing it. A replacement forced with `-replace` or `replace_triggered_by` "+
				"deletes the store and creates the new one with the entry, so remove the entry first.")
	}
	if len(v.ungrantable) > 0 {
		return diags
	}
	for _, ref := range v.resend {
		diags.AddAttributeWarning(path.Root("consumers").AtMapKey(ref),
			"A consumer group will be resolved again",
			fmt.Sprintf("The instance group %q has changed since its grant was written, so some of its "+
				"machines may not be able to mount the store. This apply sends the entry again and "+
				"asks the platform to resolve and grant the group again.", ref))
	}
	return diags
}

func ungrantableGroupErrors(refs []string) diag.Diagnostics {
	var diags diag.Diagnostics
	for _, ref := range refs {
		diags.AddAttributeError(path.Root("consumers").AtMapKey(ref), ungrantableSummary,
			ungrantableReason(ref)+" Sending the entry again would resolve whatever group the id names "+
				"now, so nothing is sent. Remove the entry, or point it at the group that should hold the access.")
	}
	return diags
}

const ungrantableSummary = "A consumer group can no longer be granted"

func ungrantableReason(ref string) string {
	return fmt.Sprintf("The platform reports that the instance group %q is being deleted, or that its "+
		"id now names a different group than the one the grant came from.", ref)
}

func refusedResendWarning(refs []string, reason string) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.AddWarning("A consumer group could not be resolved again",
		fmt.Sprintf("Sending the drifted entries %q again was refused: %s Their grants still "+
			"cover the machines they were written against. Anything else in the change was "+
			"applied without them, and plans stop proposing the re-send until the "+
			"platform's report changes.", refs, reason))
	return diags
}

func refusalMessage(resp *http.Response, body []byte) string {
	var apiErr *k0rdent.APIError
	if errors.As(k0rdent.CheckResponse(resp, body), &apiErr) && apiErr.Message != "" {
		return redactDiagnosticText(apiErr.Message) + "."
	}
	return "the platform gave no reason."
}

type refusedResends map[string]string

func (r refusedResends) remember(report grantReport, refs []string) {
	for _, ref := range refs {
		r[ref] = report[ref].addressKey()
	}
}

func (r refusedResends) forget(refs []string) {
	for _, ref := range refs {
		delete(r, ref)
	}
}

var refusedDriftKey = privateKey[refusedResends]{"refused_drift", "the refused re-send"}

func readRefused(ctx context.Context, private privateState) refusedResends {
	// Unreadable counts as nothing refused: at worst one more refused re-send.
	if marker, _ := refusedDriftKey.get(ctx, private); marker != nil {
		return marker
	}
	return refusedResends{}
}

func writeRefused(ctx context.Context, private privateWriter, marker refusedResends) diag.Diagnostics {
	if len(marker) == 0 {
		return refusedDriftKey.clear(ctx, private)
	}
	return refusedDriftKey.set(ctx, private, marker)
}

func grantsRefusedBy(store *filestore.FileStore, configured []string) diag.Diagnostics {
	if store == nil || len(configured) == 0 {
		return nil
	}
	return ungrantableGroupErrors(store.ConsumerStatus.UngrantableGroups(configured))
}
