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
)

type grantStatus struct {
	state  string
	reason string

	addresses []string
}

type grantReport map[string]grantStatus

func (g grantStatus) addressKey() string {
	addrs := append([]string(nil), g.addresses...)
	sort.Strings(addrs)
	return strings.Join(addrs, ",")
}

func (r grantReport) sortedRefs() []string {
	refs := make([]string, 0, len(r))
	for ref := range r {
		refs = append(refs, ref)
	}
	sort.Strings(refs)
	return refs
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
	refs := make([]string, 0, len(consumers.Elements()))
	for ref := range consumers.Elements() {
		refs = append(refs, ref)
	}
	return refs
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
	for _, ref := range report.sortedRefs() {
		cs := report[ref]
		if !wanted[ref] || cs.state != string(k0rdent.FileStoreConsumerStatusStateFailed) {
			continue
		}
		switch cs.reason {
		case string(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED):
			if seen, ok := refused[ref]; ok && seen == cs.addressKey() {
				v.held = append(v.held, ref)
				continue
			}
			v.resend = append(v.resend, ref)
		case string(k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE):
			v.ungrantable = append(v.ungrantable, ref)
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
		diags.Append(v.ungrantableErrors()...)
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

func (v grantVerdicts) ungrantableErrors() diag.Diagnostics {
	var diags diag.Diagnostics
	for _, ref := range v.ungrantable {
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

func warnOnConsumerFailures(ctx context.Context, m fileStoreModel, diags *diag.Diagnostics) {
	// Not grantReportOf: no address is named, so one that fails to decode drops no warning.
	if m.ConsumerStatus.IsNull() || m.ConsumerStatus.IsUnknown() {
		return
	}
	var statuses map[string]fileStoreConsumerStatusModel
	if diags.Append(m.ConsumerStatus.ElementsAs(ctx, &statuses, false)...); diags.HasError() {
		return
	}
	report := make(grantReport, len(statuses))
	for ref, cs := range statuses {
		report[ref] = grantStatus{state: cs.State.ValueString(), reason: cs.StateReason.ValueString()}
	}
	diags.Append(report.failureWarnings()...)
}

func (r grantReport) failureWarnings() diag.Diagnostics {
	const drifted = string(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED)

	var diags diag.Diagnostics
	for _, ref := range r.sortedRefs() {
		cs := r[ref]
		if cs.state != string(k0rdent.FileStoreConsumerStatusStateFailed) {
			continue
		}
		if cs.reason == drifted {
			diags.AddWarning(
				"A consumer's instance group no longer matches its grant",
				fmt.Sprintf("The grant for %q still covers the machines it was written against and "+
					"is still enforced, but the group no longer matches what the entry resolved to. "+
					"The next plan proposes sending the entry again, which asks the platform to "+
					"resolve and grant the group again.", ref),
			)
			continue
		}
		diags.AddWarning(
			"A consumer's grant did not settle",
			redactDiagnosticText(fmt.Sprintf("The grant for %q is `failed`%s. The store itself is usable; this consumer "+
				"cannot mount it.", ref,
				stateDetail(nil, cs.reason))),
		)
	}
	return diags
}

func consumersRequest(in []keyedConsumer) *[]k0rdent.Consumer {
	if in == nil {
		return nil
	}
	out := make([]k0rdent.Consumer, 0, len(in))
	for _, c := range in {
		entry := k0rdent.Consumer{
			Ref:       c.ref,
			MountPath: optionalString(c.MountPath),
		}
		if t := optionalString(c.Type); t != nil {
			kind := k0rdent.ConsumerType(*t)
			entry.Type = &kind
		}
		if lvl := optionalString(c.AccessLevel); lvl != nil {
			level := k0rdent.ConsumerAccessLevel(*lvl)
			entry.AccessLevel = &level
		}
		if c.Network != nil {
			entry.Network = zeroPtr(entry.Network)
			entry.Network.Type = k0rdent.ConsumerNetworkType(c.Network.Type.ValueString())
			entry.Network.MacAddress = optionalString(c.Network.MacAddress)
			entry.Network.Guid = optionalString(c.Network.GUID)
		}
		out = append(out, entry)
	}
	return &out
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
		switch grantEnforced(cs) {
		case grantIsEnforced:
			held = append(held, line)
		case grantMayBeEnforced:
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

type grantEnforcement int

const (
	grantNotEnforced grantEnforcement = iota
	grantIsEnforced
	grantMayBeEnforced
)

func grantEnforced(cs grantStatus) grantEnforcement {
	hasAddresses := len(cs.addresses) > 0
	switch cs.state {
	case string(k0rdent.FileStoreConsumerStatusStateActive):
		return grantIsEnforced
	case string(k0rdent.FileStoreConsumerStatusStateCreating):
		if hasAddresses {
			return grantMayBeEnforced
		}
	// A drift report never changes a grant, so `failed` with addresses is still enforced.
	case string(k0rdent.FileStoreConsumerStatusStateFailed):
		switch cs.reason {
		case string(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSHIPDRIFTED),
			string(k0rdent.FileStoreConsumerStateReasonGROUPNOLONGERGRANTABLE),
			string(k0rdent.FileStoreConsumerStateReasonGROUPMEMBERSETEMPTY),
			string(k0rdent.FileStoreConsumerStateReasonGROUPNOREADYHOSTS),
			string(k0rdent.FileStoreConsumerStateReasonNETWORKMATCHEDNOINTERFACE):
			if hasAddresses {
				return grantIsEnforced
			}
		}
	}
	return grantNotEnforced
}
