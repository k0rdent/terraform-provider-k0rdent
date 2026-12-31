package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_SecurityGroupTakeoverRuleChanges(t *testing.T) {
	cli := cliUnderTest(t)
	for _, field := range []string{"source_port_range", "destination_port_range", "name", "explicit port change"} {
		t.Run(field, func(t *testing.T) {
			t.Parallel()
			testSecurityGroupTakeoverRuleChange(t, cli, field)
		})
	}
}

func TestAccOwnership_SecurityGroupReplacementWithOmittedPortKeepsTheRow(t *testing.T) {
	cli, api := onEachCLI(t)
	kinds := ownership.Kinds()
	kind := kinds[slices.IndexFunc(kinds, func(k ownership.Kind) bool { return k.Name == ownership.SecurityGroup })]
	w := newRenamedWorld(t, ownership.Replacement{
		Kind: kind, Row: ownership.ReadyRow, Order: ownership.DeleteFirst, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, 1, api)
	w.cli = cli
	rule := ruleTo("22")
	rule["name"] = "ssh"
	delete(rule, "destination_port_range")
	w.set(map[string]any{nameIngress: []any{rule}})
	w.p.forget()
	c := w.onTheCLI()
	out := c.apply(t.Context(), w.row)
	if len(out.planErrs) != 0 || !strings.Contains(strings.Join(out.applyErrs, "\n"), "destination_port_range") ||
		out.row == nil || w.sent() != "" {
		t.Fatalf("replacement errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
	}
	gone := c.destroyNow(t.Context(), out.row)
	if gone.failed() || gone.row != nil || w.sent() != "delete" || w.uidUnder(w.next.id) != w.next.uid {
		t.Fatalf("destroy errors %q %q, row present %t, writes %q", gone.planErrs, gone.applyErrs, gone.row != nil, w.sent())
	}
}

func testSecurityGroupTakeoverRuleChange(t *testing.T, cli, field string) {
	t.Helper()
	original, configured := ruleTo("22"), ruleTo("22")
	original["name"], configured["name"] = "ssh", "ssh"
	original["source_port_range"], configured["source_port_range"] = "5000", "5000"
	changed := field == "explicit port change"
	if changed {
		configured["destination_port_range"] = "2222"
	} else {
		delete(configured, field)
	}
	w := foundAgain(t, ownership.SecurityGroup, ownership.TokenProof,
		map[string]any{nameIngress: []any{original}}, map[string]any{nameIngress: []any{configured}})
	w.cli = cli
	c := w.onTheCLI()
	got := c.apply(t.Context(), nil)
	if len(got.planErrs) != 0 || !slices.ContainsFunc(got.planWarns, func(warning string) bool {
		return strings.Contains(warning, "ingress") && strings.Contains(warning, `"ssh"`)
	}) {
		t.Errorf("plan errors %q, warnings %q, writes %q, patch %v", got.planErrs, got.planWarns, w.sent(), w.p.patched)
	}
	if changed {
		if got.failed() || got.row == nil || w.sent() != "update" {
			t.Fatalf("explicit change failed: errors %q %q, writes %q", got.planErrs, got.applyErrs, w.sent())
		}
		return
	}
	if !strings.Contains(strings.Join(got.applyErrs, "\n"), field) || got.row != nil || w.sent() != "" {
		t.Fatalf("apply errors %q, row present %t, writes %q, patch %v", got.applyErrs, got.row != nil, w.sent(), w.p.patched)
	}
	configured[field] = original[field]
	w.set(map[string]any{nameIngress: []any{configured}})
	c.configure()
	got = c.apply(t.Context(), nil)
	if got.failed() || got.row == nil || w.sent() != "" {
		t.Fatalf("retry errors %q %q, row present %t, writes %q", got.planErrs, got.applyErrs, got.row != nil, w.sent())
	}
	delete(configured, field)
	w.set(map[string]any{nameIngress: []any{configured}})
	c.configure()
	gone := c.destroyNow(t.Context(), got.row)
	if gone.failed() || gone.row != nil || w.sent() != "delete" {
		t.Fatalf("destroy errors %q %q, row present %t, writes %q", gone.planErrs, gone.applyErrs, gone.row != nil, w.sent())
	}
}
