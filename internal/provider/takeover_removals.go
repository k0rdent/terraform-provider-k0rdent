package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const takeoverRemovalSummary = "Taking over removes entries from "

// takeoverWarnings uses the object the create plan already read.
func takeoverWarnings[B any](warn func(context.Context, *plannedCreate, *B, *diag.Diagnostics)) func(context.Context, *plannedCreate, createLookup, *resource.ModifyPlanResponse) {
	return planTakeoverOf(func(ctx context.Context, p *plannedCreate, got *B, resp *resource.ModifyPlanResponse) {
		warn(ctx, p, got, &resp.Diagnostics)
	})
}

func planTakeoverOf[B any](plan func(context.Context, *plannedCreate, *B, *resource.ModifyPlanResponse)) func(context.Context, *plannedCreate, createLookup, *resource.ModifyPlanResponse) {
	return func(ctx context.Context, p *plannedCreate, live createLookup, resp *resource.ModifyPlanResponse) {
		if live.state != failedState {
			if got, ok := live.object.(*B); ok && got != nil {
				plan(ctx, p, got, resp)
			}
		}
	}
}

func explicitTakeoverValue(ctx context.Context, p *plannedCreate, at path.Path) bool {
	var configured, planned attr.Value
	return !p.config.GetAttribute(ctx, at, &configured).HasError() &&
		hasKnownValue(configured) && knownThrough(ctx, configured) &&
		!p.plan.GetAttribute(ctx, at, &planned).HasError() &&
		hasKnownValue(planned) && knownThrough(ctx, planned)
}

func removedTakeoverEntries(have, want []string) []string {
	kept := make(map[string]bool, len(want))
	for _, key := range want {
		kept[key] = true
	}
	var removed []string
	for _, key := range have {
		if !kept[key] {
			removed = append(removed, key)
		}
	}
	slices.Sort(removed)
	return slices.Compact(removed)
}

func warnTakeoverRemoval(diags *diag.Diagnostics, at path.Path, field, kind, id string, removed []string) {
	if len(removed) == 0 {
		return
	}
	diags.AddAttributeWarning(at, takeoverRemovalSummary+field, redactDiagnosticText(fmt.Sprintf(
		"Taking over the %s %q removes %s from `%s`. Add those entries to the configuration to keep them.",
		kind, id, quoteEach(removed), field)))
}

func takeoverTagKeys[V any](tags map[string]V) []string {
	keys := slices.Collect(maps.Keys(tags))
	return slices.DeleteFunc(keys, isOwnershipTag)
}

func warnTakeoverTags(ctx context.Context, p *plannedCreate, kind, id string, want, have tenantMetadata, diags *diag.Diagnostics) {
	at := path.Root("tags")
	if !explicitTakeoverValue(ctx, p, at) || want.TagsAll.IsUnknown() {
		return
	}
	md, changed, ds := want.takeover(ctx, have)
	if changed && md.Tags != nil && !ds.HasError() {
		warnTakeoverRemoval(diags, at, "tags", kind, id,
			removedTakeoverEntries(takeoverTagKeys(stringElements(have.sent())), takeoverTagKeys(*md.Tags)))
	}
}

func takeoverTaintKeys(taints *[]k0rdent.NodeTaint) []string {
	keys := make([]string, 0, len(derefOrNil(taints)))
	for _, taint := range derefOrNil(taints) {
		keys = append(keys, taint.Key+"/"+string(taint.Effect))
	}
	return keys
}
