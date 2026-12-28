package provider

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// coreRow is one resource in Terraform's state.
type coreRow struct {
	value   tftypes.Value
	private []byte
	tainted bool
}

func (r *coreRow) prior(obj tftypes.Object) (tftypes.Value, []byte) {
	if r == nil {
		return tftypes.NewValue(obj, nil), nil
	}
	return r.value, r.private
}

// coreRun records the state and diagnostics from one Terraform command.
type coreRun struct {
	row *coreRow
	// deposed is an old row that create_before_destroy left in state. Only the
	// real CLI has one.
	deposed              *coreRow
	action               string
	planErrs, applyErrs  []string
	planWarns, applyWarn []string
}

func (r coreRun) failed() bool { return len(r.planErrs)+len(r.applyErrs) > 0 }

// ownershipCore models Terraform's steps for one resource. It creates separate
// provider instances for planning and applying the saved plan.
// TestAccOwnership_CellsOnTheCLI checks cases from the same table
// against the real CLI.
type ownershipCore struct {
	t *testing.T
	// start is a provider process with the configuration.
	start func() *protocolRun
	// between runs after the plan and before the apply of it, if it's set.
	between func()
	// skipRefresh is `-refresh=false`.
	skipRefresh bool
	// force is `-replace` with the address.
	force bool
}

func warningsOf(diags []*tfprotov6.Diagnostic) []string {
	var out []string
	for _, d := range diags {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning {
			out = append(out, d.Summary+": "+d.Detail)
		}
	}
	return out
}

// refresh reads the row. A nil row afterwards is one the refresh dropped.
func (c ownershipCore) refresh(p *protocolRun, row *coreRow, out *coreRun) *coreRow {
	c.t.Helper()
	if row == nil || c.skipRefresh {
		return row
	}
	resp, err := p.ps.ReadResource(c.t.Context(), &tfprotov6.ReadResourceRequest{
		TypeName: p.typeName, CurrentState: p.dynamic(row.value), Private: row.private,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	out.planErrs = append(out.planErrs, diagnosticErrors(resp.Diagnostics)...)
	out.planWarns = append(out.planWarns, warningsOf(resp.Diagnostics)...)
	if len(diagnosticErrors(resp.Diagnostics)) > 0 {
		return row
	}
	value := p.value(resp.NewState)
	if value.IsNull() {
		return nil
	}
	return &coreRow{value: value, private: resp.Private, tainted: row.tainted}
}

const (
	coreNoOp    = "no-op"
	coreCreate  = "create"
	coreUpdate  = "update"
	coreReplace = "replace"
	coreDelete  = "delete"
)

// change is a planned action. private goes to the delete half of a
// replacement as well, which is how a plan can leave it a mark.
type change struct {
	action string
	plan   protoPlan
}

func (c ownershipCore) ask(p *protocolRun, prior tftypes.Value, private []byte, out *coreRun) (protoPlan, bool) {
	c.t.Helper()
	resp, err := p.ps.PlanResourceChange(c.t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: p.typeName, PriorState: p.dynamic(prior), ProposedNewState: p.dynamic(p.proposed(prior)),
		Config: p.dynamic(p.config), PriorPrivate: private,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	out.planErrs = append(out.planErrs, diagnosticErrors(resp.Diagnostics)...)
	out.planWarns = append(out.planWarns, warningsOf(resp.Diagnostics)...)
	if len(diagnosticErrors(resp.Diagnostics)) > 0 {
		return protoPlan{}, false
	}
	return protoPlan{state: p.value(resp.PlannedState), private: resp.PlannedPrivate, replace: resp.RequiresReplace}, true
}

// plan models Terraform's normal planning step. Terraform plans a tainted row
// as a create without private data. For an untainted row that needs
// replacement, Terraform plans a second time as a create with
// the row's private data.
func (c ownershipCore) plan(p *protocolRun, row *coreRow, out *coreRun) (change, bool) {
	c.t.Helper()
	null := tftypes.NewValue(p.obj, nil)
	if row == nil {
		planned, ok := c.ask(p, null, nil, out)
		return change{coreCreate, planned}, ok
	}
	if row.tainted {
		planned, ok := c.ask(p, null, nil, out)
		return change{coreReplace, planned}, ok
	}
	planned, ok := c.ask(p, row.value, row.private, out)
	switch {
	case !ok:
		return change{}, false
	case c.force || c.replaces(planned, row.value):
		planned, ok = c.ask(p, null, planned.private, out)
		return change{coreReplace, planned}, ok
	case planned.state.Equal(row.value):
		return change{coreNoOp, planned}, true
	}
	return change{coreUpdate, planned}, true
}

func (c ownershipCore) replaces(planned protoPlan, prior tftypes.Value) bool {
	c.t.Helper()
	for _, at := range planned.replace {
		was, _, wasErr := tftypes.WalkAttributePath(prior, at)
		now, _, nowErr := tftypes.WalkAttributePath(planned.state, at)
		before, isValue := was.(tftypes.Value)
		after, isPlanned := now.(tftypes.Value)
		if wasErr != nil || nowErr != nil || !isValue || !isPlanned || !before.Equal(after) {
			return true
		}
	}
	return false
}

// check is the validation Terraform runs before it plans.
func (c ownershipCore) check(p *protocolRun, out *coreRun) bool {
	c.t.Helper()
	resp, err := p.ps.ValidateResourceConfig(c.t.Context(), &tfprotov6.ValidateResourceConfigRequest{
		TypeName: p.typeName, Config: p.dynamic(p.config),
		ClientCapabilities: &tfprotov6.ValidateResourceConfigClientCapabilities{WriteOnlyAttributesAllowed: true},
	})
	if err != nil {
		c.t.Fatal(err)
	}
	errs := diagnosticErrors(resp.Diagnostics)
	out.planErrs = append(out.planErrs, errs...)
	return len(errs) == 0
}

// apply plans, and applies that saved plan in a new process.
func (c ownershipCore) apply(ctx context.Context, row *coreRow) coreRun {
	c.t.Helper()
	var out coreRun
	p := c.start()
	out.row = row
	if !c.check(p, &out) {
		return out
	}
	refreshed := c.refresh(p, row, &out)
	if len(out.planErrs) > 0 {
		return out
	}
	planned, ok := c.plan(p, refreshed, &out)
	out.action = planned.action
	if !ok {
		return out
	}
	out.row = refreshed
	if c.between != nil {
		c.between()
	}
	c.carryOut(ctx, planned, &out)
	return out
}

func (c ownershipCore) carryOut(ctx context.Context, planned change, out *coreRun) {
	c.t.Helper()
	p := c.start()
	switch planned.action {
	case coreNoOp:
		return
	case coreReplace:
		if !c.remove(ctx, p, planned.plan.private, out) {
			return
		}
	}
	// Terraform plans once more before it sends a create or an update.
	var again coreRun
	prior, private := out.row.prior(p.obj)
	now, ok := c.ask(p, prior, private, &again)
	out.applyErrs = append(out.applyErrs, again.planErrs...)
	if !ok {
		return
	}
	if why := incompatible(tftypes.NewAttributePath(), planned.plan.state, now.state); why != "" {
		out.applyWarn = append(out.applyWarn, again.planWarns...)
		out.applyErrs = append(out.applyErrs, "Terraform: Provider produced inconsistent final plan: "+why)
		return
	}
	done := p.apply(ctx, prior, now)
	errs := diagnosticErrors(done.diags)
	out.applyErrs = append(out.applyErrs, errs...)
	out.applyWarn = append(out.applyWarn, warningsOf(done.diags)...)
	why := incompatible(tftypes.NewAttributePath(), now.state, done.state)
	switch {
	case done.state.IsNull() && len(errs) == 0:
		out.applyErrs = append(out.applyErrs, "Terraform: Missing Resource State After Create")
	case done.state.IsNull():
		out.row = nil
	default:
		if len(errs) == 0 && why != "" {
			errs = append(errs, "Terraform: Provider produced inconsistent result after apply: "+why)
			out.applyErrs = append(out.applyErrs, errs...)
		}
		created := planned.action != coreUpdate
		out.row = &coreRow{value: done.state, private: done.private, tainted: created && len(errs) > 0}
	}
}

// incompatible checks whether a value matches the plan and returns "" for a
// match. Only a value that was unknown at plan time can resolve to any value.
func incompatible(at *tftypes.AttributePath, planned, actual tftypes.Value) string {
	if !planned.IsKnown() {
		return ""
	}
	if planned.IsNull() != actual.IsNull() || !actual.IsKnown() {
		return fmt.Sprintf("%s was %s and is %s", at, planned, actual)
	}
	var was, now map[string]tftypes.Value
	if planned.IsNull() || planned.As(&was) != nil || actual.As(&now) != nil {
		// Sets with unknown members would need Terraform's own search for a match.
		if planned.IsFullyKnown() && !planned.Equal(actual) {
			return fmt.Sprintf("%s was %s and is %s", at, planned, actual)
		}
		return ""
	}
	for _, name := range slices.Sorted(maps.Keys(was)) {
		if why := incompatible(at.WithAttributeName(name), was[name], now[name]); why != "" {
			return why
		}
	}
	return ""
}

func (c ownershipCore) remove(ctx context.Context, p *protocolRun, private []byte, out *coreRun) bool {
	c.t.Helper()
	done := p.apply(ctx, out.row.value, protoPlan{state: tftypes.NewValue(p.obj, nil), private: private})
	errs := diagnosticErrors(done.diags)
	out.applyErrs = append(out.applyErrs, errs...)
	out.applyWarn = append(out.applyWarn, warningsOf(done.diags)...)
	if len(errs) > 0 {
		if !done.state.IsNull() {
			// The row keeps the private data the provider returned with the error.
			out.row = &coreRow{value: done.state, private: done.private, tainted: out.row.tainted}
		}
		return false
	}
	out.row = nil
	return true
}

// destroy models `plan -destroy` and the subsequent apply. With resources in
// state, Terraform first runs a normal plan. Failure there blocks destroy. A
// separate provider instance plans the deletions.
func (c ownershipCore) destroy(ctx context.Context, row *coreRow) coreRun {
	c.t.Helper()
	var out coreRun
	p := c.start()
	out.row = row
	if !c.check(p, &out) {
		return out
	}
	refreshed := c.refresh(p, row, &out)
	if len(out.planErrs) > 0 {
		return out
	}
	if _, ok := c.plan(p, refreshed, &out); !ok {
		return out
	}
	out.row, out.action = refreshed, coreNoOp
	if refreshed == nil {
		return out
	}
	out.action = coreDelete
	private := c.planDelete(c.start(), refreshed, &out)
	if len(out.planErrs) > 0 {
		return out
	}
	c.remove(ctx, c.start(), private, &out)
	return out
}

// planDelete is the plan of a row's delete, and returns its private data.
func (c ownershipCore) planDelete(p *protocolRun, row *coreRow, out *coreRun) []byte {
	c.t.Helper()
	null := tftypes.NewValue(p.obj, nil)
	resp, err := p.ps.PlanResourceChange(c.t.Context(), &tfprotov6.PlanResourceChangeRequest{
		TypeName: p.typeName, PriorState: p.dynamic(row.value), ProposedNewState: p.dynamic(null),
		Config: p.dynamic(null), PriorPrivate: row.private,
	})
	if err != nil {
		c.t.Fatal(err)
	}
	out.planErrs = append(out.planErrs, diagnosticErrors(resp.Diagnostics)...)
	return resp.PlannedPrivate
}

// refreshOnly is `apply -refresh-only`.
func (c ownershipCore) refreshOnly(row *coreRow) coreRun {
	c.t.Helper()
	out := coreRun{action: coreNoOp}
	out.row = c.refresh(c.start(), row, &out)
	return out
}
