package provider

import (
	"maps"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_SecurityGroupTakeoverAddsBroaderRule(t *testing.T) {
	cli := cliUnderTest(t)
	ssh := ruleTo("22")
	ssh["name"] = "ssh"
	allPorts := maps.Clone(ssh)
	delete(allPorts, "name")
	delete(allPorts, "destination_port_range")
	w := foundAgain(t, ownership.SecurityGroup, ownership.TokenProof,
		map[string]any{nameIngress: []any{ssh}}, map[string]any{nameIngress: []any{allPorts, ssh}})
	w.cli = cli
	out := w.onTheCLI().apply(t.Context(), nil)
	if out.failed() || out.row == nil || w.boundTo(out.row) != w.uid || w.sent() != "update" {
		t.Fatalf("takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
	}
	w.wantRules("the update", w.p.patched["rules"], []string{"<nil>", "22"}, nil)
}

func TestAccOwnership_SecurityGroupTakeoverNamesAnUnnamedRule(t *testing.T) {
	cli := cliUnderTest(t)
	narrow := ruleTo("22")
	delete(narrow, "name")
	wider := maps.Clone(narrow)
	delete(wider, "destination_port_range")
	w := foundAgain(t, ownership.SecurityGroup, ownership.TokenProof,
		map[string]any{nameIngress: []any{narrow}}, map[string]any{nameIngress: []any{wider}})
	w.cli = cli
	out := w.onTheCLI().apply(t.Context(), nil)
	if len(out.planErrs) != 0 || len(out.applyErrs) == 0 || out.row != nil || w.sent() != "" {
		t.Fatalf("takeover errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
	}
	containsAll(t, "apply error", strings.Join(out.applyErrs, "\n"), "unnamed ingress rule", "destination_port_range")
}
