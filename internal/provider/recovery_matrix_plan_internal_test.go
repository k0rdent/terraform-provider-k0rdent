package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func checkRecoveryNoRemovalWarning(t *testing.T, variant string, warnings []string) {
	t.Helper()
	if !slices.Contains([]string{"same", "larger", "more"}, variant) {
		return
	}
	for _, warning := range warnings {
		if strings.HasPrefix(warning, takeoverRemovalSummary) || strings.HasPrefix(warning, takeoverRuleChangeSummary) ||
			strings.Contains(warning, "drops the current signing secret") {
			t.Errorf("rule 2: %s configuration received a removal warning: %s", variant, warning)
		}
	}
}

func checkRecoveryRefusal(t *testing.T, w *ownedWorld, core ownershipCore, phase recoveryPhase, writes []string, done coreRun) {
	t.Helper()
	if len(writes) != 0 {
		t.Errorf("rule 4: refusal sent %v, plan errors=%q, apply errors=%q", writes, done.planErrs, done.applyErrs)
	}
	// A validation error can stop before the apply encounters the failed object.
	provenFailedCreate := phase == recoveryFailed && len(done.planErrs) == 0 &&
		slices.Contains([]string{ownership.Cluster, ownership.Subnet, ownership.FileStore}, w.cell.Kind.Name)
	if !provenFailedCreate {
		if done.row != nil {
			t.Errorf("rule 4: refusal saved a row, plan errors=%q, apply errors=%q", done.planErrs, done.applyErrs)
		}
		return
	}
	if !slices.ContainsFunc(done.applyErrs, func(message string) bool {
		return strings.HasPrefix(message, "The "+w.cell.Kind.Name+"'s create failed:")
	}) {
		t.Errorf("rule 4: apply did not identify a failed create: %q", done.applyErrs)
	}
	if done.row == nil || !done.row.tainted || w.boundTo(done.row) != w.uid {
		t.Fatalf("rule 4: a proven failed create must save a tainted row bound to %q", w.uid)
	}
	plan, _, next, ok := nextRecoveryPlan(core, done.row)
	if !ok || next.failed() || plan.action != coreReplace {
		t.Errorf("rule 4: the next plan for the failed create = %q, errors=%q", plan.action, next.planErrs)
	}
}

func omittedPath(changed, variant string) string {
	if variant != "omitted" {
		return ""
	}
	if changed == recoveryCount || changed == recoveryGroupSize {
		return nameNodePool + "." + recoveryWorker
	}
	return changed
}

func nextRecoveryPlan(core ownershipCore, row *coreRow) (change, *coreRow, coreRun, bool) {
	run := core.start()
	var result coreRun
	refreshed := core.refresh(run, row, &result)
	planned, ok := core.plan(run, refreshed, &result)
	return planned, refreshed, result, ok
}

func checkRecoveryNextPlan(t *testing.T, core ownershipCore, row *coreRow, omitted string) {
	t.Helper()
	planned, prior, result, ok := nextRecoveryPlan(core, row)
	switch {
	case ok && !result.failed() && planned.action == coreNoOp:
		return
	case ok && !result.failed() && planned.action == coreUpdate && omitted != "":
		checkRecoveryOmittedUpdate(t, core.start(), prior.value, planned.plan.state, omitted)
	default:
		t.Errorf("rule 5: next plan = %q, errors=%q, warnings=%q", planned.action, result.planErrs, result.planWarns)
	}
}

func checkRecoveryOmittedUpdate(t *testing.T, run *protocolRun, prior, planned tftypes.Value, omitted string) {
	t.Helper()
	schema, err := run.ps.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	attrs := schema.ResourceSchemas[run.typeName].Block.Attributes
	normalized, err := tftypes.Transform(planned, func(at *tftypes.AttributePath, value tftypes.Value) (tftypes.Value, error) {
		if value.IsKnown() || !recoveryComputed(attrs, at) {
			return value, nil
		}
		configured, _, configErr := tftypes.WalkAttributePath(run.config, at)
		if cfg, ok := configured.(tftypes.Value); configErr == nil && ok && !cfg.IsNull() {
			return value, nil
		}
		was, _, priorErr := tftypes.WalkAttributePath(prior, at)
		if old, ok := was.(tftypes.Value); priorErr == nil && ok {
			return old, nil
		}
		return value, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	diffs, err := prior.Diff(normalized)
	if err != nil {
		t.Fatal(err)
	}
	if len(diffs) == 0 {
		t.Errorf("rule 5: next plan reports an update without changing the omitted setting %s", omitted)
	}
	for _, diff := range diffs {
		path := recoveryDiffPath(diff.Path)
		if omitted == "tags" && (path == "tags_all" || strings.HasPrefix(path, "tags_all.")) {
			continue // tags_all is tags plus the provider's default_tags.
		}
		if path != omitted && !strings.HasPrefix(path, omitted+".") {
			t.Errorf("rule 5: next plan after omitting %s also changes %s", omitted, diff.Path)
		}
	}
}

func recoveryComputed(attrs []*tfprotov6.SchemaAttribute, at *tftypes.AttributePath) bool {
	var field *tfprotov6.SchemaAttribute
	for _, step := range at.Steps() {
		name, named := step.(tftypes.AttributeName)
		if !named {
			continue
		}
		i := slices.IndexFunc(attrs, func(a *tfprotov6.SchemaAttribute) bool { return a.Name == string(name) })
		if i < 0 {
			return false
		}
		field = attrs[i]
		attrs = nil
		if field.NestedType != nil {
			attrs = field.NestedType.Attributes
		}
	}
	return field != nil && field.Computed
}

func recoveryDiffPath(at *tftypes.AttributePath) string {
	var path []string
	for _, step := range at.Steps() {
		switch key := step.(type) {
		case tftypes.AttributeName:
			path = append(path, string(key))
		case tftypes.ElementKeyString:
			path = append(path, string(key))
		}
	}
	return strings.Join(path, ".")
}
