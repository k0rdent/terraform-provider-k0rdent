package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_SecurityGroupReplacementPlansAgainWithKnownRules(t *testing.T) {
	for _, input := range []struct{ field, value string }{{"name", "ssh"}, {"source_prefix", "203.0.113.0/24"}} {
		t.Run(input.field, func(t *testing.T) {
			checkSecurityGroupReplacementWithKnownRules(t, input.field, input.value)
		})
	}
}

func checkSecurityGroupReplacementWithKnownRules(t *testing.T, field, value string) {
	t.Helper()
	w, c := securityGroupReplacementWithRuleInput(t, ownership.DeleteFirst, field, value)
	out := c.apply(t.Context(), w.row)
	if len(out.planErrs) != 0 || len(out.applyErrs) == 0 || out.row == nil || w.sent() != "" {
		t.Fatalf("replacement errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
	}
	containsAll(t, "plan warning", strings.Join(out.planWarns, "\n"), "Could not compare", "terraform apply -target='<dependency-address>'")
	containsAll(t, "apply error", strings.Join(out.applyErrs, "\n"), "terraform apply -target='<dependency-address>'")
	errs, _, _ := c.run(t.Context(), "apply", "-auto-approve", "-target=terraform_data.ingress")
	if len(errs) != 0 || w.sent() != "" {
		t.Fatalf("targeted apply errors %q, writes %q", errs, w.sent())
	}
	done := c.next(t.Context())
	if done.failed() || done.row == nil || w.boundTo(done.row) != w.next.uid || w.sent() != "delete" {
		t.Fatalf("retry errors %q %q, row present %t, writes %q", done.planErrs, done.applyErrs, done.row != nil, w.sent())
	}
}

func TestAccOwnership_SecurityGroupReplacementKeepsOriginalWithInvalidComputedRule(t *testing.T) {
	for _, input := range []struct{ field, value string }{{"source_prefix", "203.0.113.1/24"}, {"action", "wrong"}} {
		t.Run(input.field, func(t *testing.T) {
			w, c := securityGroupReplacementWithRuleInput(t, ownership.DeleteFirst, input.field, input.value)
			out := c.apply(t.Context(), w.row)
			if len(out.planErrs) != 0 || len(out.applyErrs) == 0 || out.row == nil ||
				w.boundTo(out.row) != w.own.uid || w.uidUnder(w.own.id) != w.own.uid || w.sent() != "" {
				t.Fatalf("replacement errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
			}
			containsAll(t, "apply error", strings.Join(out.applyErrs, "\n"), "terraform apply -target='<dependency-address>'")
		})
	}
}

func TestAccOwnership_SecurityGroupCreateFirstKeepsRuleWithRepeatedName(t *testing.T) {
	w, c := securityGroupReplacementWithRuleInput(t, ownership.CreateFirst, "source_prefix", "203.0.113.0/24")
	kept, added := ruleTo("22"), ruleTo("22")
	kept["name"], added["name"] = "ssh", "ssh"
	kept["source_prefix"] = "${terraform_data.ingress.output}"
	added["source_prefix"] = "198.51.100.0/24"
	delete(added, "destination_port_range")
	w.set(map[string]any{nameIngress: []any{kept, added}})
	c.configure()
	out := c.apply(t.Context(), w.row)
	warnings := strings.Join(out.planWarns, "\n")
	if strings.Contains(warnings, "The takeover leaves out a security group rule setting") {
		t.Errorf("plan reports a setting omitted from a rule that apply keeps: %s", warnings)
	}
	containsAll(t, "plan warning", warnings, "Unless `create_before_destroy` is set")
	if out.failed() || out.row == nil || w.boundTo(out.row) != w.next.uid || w.sent() != "update, delete" {
		t.Fatalf("replacement errors %q %q, row present %t, writes %q", out.planErrs, out.applyErrs, out.row != nil, w.sent())
	}
}

func securityGroupReplacementWithRuleInput(t *testing.T, order ownership.Order, field, value string) (*renamedWorld, terraformCLI) {
	t.Helper()
	cli, api := onEachCLI(t)
	kinds := ownership.Kinds()
	kind := kinds[slices.IndexFunc(kinds, func(k ownership.Kind) bool { return k.Name == ownership.SecurityGroup })]
	had := ruleTo("22")
	had["name"] = "ssh"
	w := newRenamedWorldWith(t, ownership.Replacement{
		Kind: kind, Row: ownership.ReadyRow, Order: order, There: ownership.Ready,
		Proof: ownership.UIDProof, Command: ownership.Apply,
	}, 1, api, map[string]any{nameIngress: []any{had}})
	w.cli = cli
	rule := ruleTo("22")
	rule["name"] = "ssh"
	rule[field] = "${terraform_data.ingress.output}"
	w.set(map[string]any{nameIngress: []any{rule}})
	w.p.forget()
	c := w.onTheCLI()
	c.write("input.tf.json", map[string]any{"resource": map[string]any{
		bystander: map[string]any{"ingress": map[string]any{"input": value}},
	}})
	return w, c
}

func TestSecurityGroupTakeoverOmissionAdvice(t *testing.T) {
	t.Parallel()
	had, want := ruleTo("22"), ruleTo("22")
	delete(want, "destination_port_range")
	w := foundAgain(t, ownership.SecurityGroup, ownership.TokenProof,
		map[string]any{nameIngress: []any{had}}, map[string]any{nameIngress: []any{want}})
	out := w.apply()
	advice := strings.Join(out.applyErrs, "\n")
	containsAll(t, "apply error", advice, "Copy the current value", "terraform apply", "After the takeover succeeds", "terraform plan")
	if strings.Contains(advice, "terraform import") {
		t.Errorf("the error advises an import even when the address is already managed: %s", advice)
	}
	w.set(map[string]any{nameIngress: []any{had}})
	w.applies()
	w.holds(w.uid)
	w.set(map[string]any{nameIngress: []any{want}})
	w.applies()
	if w.sent() != "update" {
		t.Fatalf("clearing the port after takeover sent %q", w.sent())
	}
}
