package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAccOwnership_SecurityGroupReplacementPlansAgainWithKnownRules(t *testing.T) {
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
	rule["source_prefix"] = "${terraform_data.ingress.output}"
	w.set(map[string]any{nameIngress: []any{rule}})
	w.p.forget()
	c := w.onTheCLI()
	c.write("input.tf.json", map[string]any{"resource": map[string]any{
		bystander: map[string]any{"ingress": map[string]any{"input": "203.0.113.0/24"}},
	}})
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
