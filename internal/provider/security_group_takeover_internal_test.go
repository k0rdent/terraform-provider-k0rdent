package provider

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func ruleTo(port string) map[string]any {
	return map[string]any{
		"name": "to-" + port, "action": "permit", "protocol": "tcp", "source_prefix": "203.0.113.0/24",
		"destination_prefix": "0.0.0.0/0", "destination_port_range": port,
	}
}

// rulePorts are the ports of the rules of one direction, in order.
func rulePorts(t *testing.T, rules any, direction string) []string {
	t.Helper()
	set, ok := rules.(map[string]any)
	if !ok {
		t.Fatalf("the rules are %T", rules)
	}
	list, ok := set[direction].([]any)
	if !ok {
		t.Fatalf("the rules have no list of %s: %v", direction, set)
	}
	out := make([]string, len(list))
	for i, item := range list {
		rule, isRule := item.(map[string]any)
		if !isRule {
			t.Fatalf("a rule is %T", item)
		}
		out[i] = fmt.Sprint(rule["destinationPortRange"])
	}
	return out
}

func (w *ownedWorld) wantRules(what string, rules any, ingress, egress []string) {
	w.t.Helper()
	for direction, want := range map[string][]string{nameIngress: ingress, nameEgress: egress} {
		if got := rulePorts(w.t, rules, direction); !slices.Equal(got, want) {
			w.t.Errorf("%s has %s rules to %v, want %v", what, direction, got, want)
		}
	}
}

// rulesTakeover is a takeover of a group that has an ingress rule to port 22
// and an egress rule to port 53.
type rulesTakeover struct {
	name string
	// now is what the configuration has instead.
	now map[string]any
	// update indicates whether the takeover changes the group. rules indicates
	// whether the update includes rules.
	update, rules bool
	// ingress and egress are the rules after it.
	ingress, egress []string
	// kept are the directions that the configuration leaves out.
	kept []string
}

func rulesTakeovers() []rulesTakeover {
	none, ssh, dns := []any{}, []string{"22"}, []string{"53"}
	return []rulesTakeover{
		{name: "egress left out, other ingress", now: map[string]any{nameIngress: []any{ruleTo("2222")}, nameEgress: none},
			update: true, rules: true, ingress: []string{"2222"}, egress: dns, kept: []string{nameEgress}},
		{name: "ingress left out, other egress", now: map[string]any{nameIngress: none, nameEgress: []any{ruleTo("5353")}},
			update: true, rules: true, ingress: ssh, egress: []string{"5353"}, kept: []string{nameIngress}},
		{name: "egress left out, same ingress", now: map[string]any{nameIngress: []any{ruleTo("22")}, nameEgress: none},
			ingress: ssh, egress: dns, kept: []string{nameEgress}},
		{name: "ingress left out, same egress", now: map[string]any{nameIngress: none, nameEgress: []any{ruleTo("53")}},
			ingress: ssh, egress: dns, kept: []string{nameIngress}},
		{name: "both left out", now: map[string]any{nameIngress: none, nameEgress: none},
			ingress: ssh, egress: dns, kept: []string{nameIngress, nameEgress}},
		{name: "both left out, new name", now: map[string]any{nameIngress: none, nameEgress: none, nameDisplayName: "new"},
			update: true, ingress: ssh, egress: dns, kept: []string{nameIngress, nameEgress}},
		{name: "both configured", now: map[string]any{nameIngress: []any{ruleTo("2222")}, nameEgress: []any{ruleTo("5353"), ruleTo("53")}},
			update: true, rules: true, ingress: []string{"2222"}, egress: []string{"5353", "53"}},
	}
}

func (c rulesTakeover) start(t *testing.T, proof ownership.Proof) *ownedWorld {
	t.Helper()
	w := foundAgain(t, ownership.SecurityGroup, proof,
		map[string]any{nameIngress: []any{ruleTo("22")}, nameEgress: []any{ruleTo("53")}}, c.now)
	w.wantRules("before the takeover, the group", w.live()["rules"], []string{"22"}, []string{"53"})
	return w
}

func keptRulesWarning(direction string) string {
	return "The takeover keeps the security group's " + direction + " rules"
}

// check verifies the takeover's requests, diagnostics, and resulting state.
func (c rulesTakeover) check(w *ownedWorld, done coreRun) {
	w.t.Helper()
	if done.failed() {
		w.t.Fatalf("the takeover failed: %q %q", done.planErrs, done.applyErrs)
	}
	if want := map[bool]string{true: "update"}[c.update]; w.sent() != want {
		w.t.Errorf("the takeover sent %q, want %q", w.sent(), want)
	}
	rules, sent := w.p.patched["rules"]
	if sent != c.rules {
		w.t.Errorf("the update is %v, want rules in it: %v", w.p.patched, c.rules)
	}
	if sent {
		w.wantRules("the update", rules, c.ingress, c.egress)
	}
	w.wantRules("after the takeover, the group", w.live()["rules"], c.ingress, c.egress)
	for when, said := range map[string][]string{"plan": done.planWarns, "apply": done.applyWarn} {
		for _, direction := range []string{nameIngress, nameEgress} {
			warned := slices.ContainsFunc(said, func(s string) bool { return strings.HasPrefix(s, keptRulesWarning(direction)) })
			if warned != slices.Contains(c.kept, direction) {
				w.t.Errorf("the %s warns about the %s rules: %v, want %v: %q", when, direction, warned, !warned, said)
			}
		}
	}
	w.keeps(w.uid)
}

// goes checks that the plan after the takeover removes the rules it kept, as an
// ordinary update does when the blocks are gone.
func (c rulesTakeover) goes(w *ownedWorld) {
	w.t.Helper()
	w.p.forget()
	done := w.apply()
	want := coreNoOp
	if len(c.kept) > 0 {
		want = coreUpdate
	}
	if done.failed() || done.action != want {
		w.t.Fatalf("the next plan is %q, want %q: %q %q", done.action, want, done.planErrs, done.applyErrs)
	}
	left := map[string][]string{nameIngress: c.ingress, nameEgress: c.egress}
	for _, direction := range c.kept {
		left[direction] = nil
	}
	w.wantRules("after the next apply, the group", w.live()["rules"], left[nameIngress], left[nameEgress])
	w.keeps(w.uid)
	w.settled()
}

// A direction without a rule block is left out, so a takeover keeps its rules
// and says so. The API takes both directions together or none.
func TestASecurityGroupTakeoverKeepsADirectionThatIsLeftOut(t *testing.T) {
	t.Parallel()
	for _, c := range rulesTakeovers() {
		for by, proof := range takeoverProofs(ownership.SecurityGroup) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.start(t, proof)
				c.check(w, w.apply())
				c.goes(w)
			})
		}
	}
}

// TestASecurityGroupTakeoverStoppedAfterItsUpdateKeepsTheRules checks that
// retrying takeover after an interrupted update sends no further writes
// because the group still has its rules.
func TestASecurityGroupTakeoverStoppedAfterItsUpdateKeepsTheRules(t *testing.T) {
	t.Parallel()
	for _, c := range rulesTakeovers() {
		if !c.update {
			continue
		}
		for by, proof := range takeoverProofs(ownership.SecurityGroup) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.start(t, proof)
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				w.p.updated = func(map[string]any) { stop() }
				stopped := w.core().apply(ctx, nil)
				w.p.updated = nil
				if !stopped.failed() || stopped.row != nil || w.sent() != "update" {
					t.Fatalf("the stopped takeover sent %q and left %+v: %q", w.sent(), stopped.row, stopped.applyErrs)
				}
				w.wantRules("after the stop, the group", w.live()["rules"], c.ingress, c.egress)
				w.p.forget()
				w.p.patched = nil
				retry := c
				retry.update, retry.rules = false, false
				retry.check(w, w.apply())
				retry.goes(w)
			})
		}
	}
}

// TestAccOwnership_ASecurityGroupTakeoverKeepsADirection runs the takeovers
// above on the real CLI.
func TestAccOwnership_ASecurityGroupTakeoverKeepsADirection(t *testing.T) {
	cli := cliUnderTest(t)
	for _, c := range rulesTakeovers() {
		for by, proof := range takeoverProofs(ownership.SecurityGroup) {
			t.Run(c.name+"/"+by, func(t *testing.T) {
				t.Parallel()
				w := c.start(t, proof)
				w.cli = cli
				done := w.onTheCLI().apply(t.Context(), nil)
				c.check(w, done)
				want := coreNoOp
				if len(c.kept) > 0 {
					want = coreUpdate
				}
				if next := w.onTheCLI().apply(t.Context(), done.row); next.failed() || next.action != want {
					t.Fatalf("the next plan is %q, want %q: %q %q", next.action, want, next.planErrs, next.applyErrs)
				}
				w.keeps(w.uid)
			})
		}
	}
}

// cliUnderTest is the CLI for a test that needs one.
func cliUnderTest(t *testing.T) string {
	t.Helper()
	cli := os.Getenv("TF_ACC_TERRAFORM_PATH")
	if os.Getenv("TF_ACC") == "" || cli == "" {
		t.Skip("set TF_ACC and TF_ACC_TERRAFORM_PATH to run it on the CLI")
	}
	// The plugin server logs every request to stderr otherwise.
	t.Setenv("TF_LOG_SDK_PROTO", "off")
	t.Setenv("TF_LOG_SDK_FRAMEWORK", "off")
	return cli
}
