package provider

import (
	"slices"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestSecurityGroupEmptyCreateWarnsAndStillAllowsDestroy(t *testing.T) {
	t.Parallel()
	checkEmptySecurityGroup(t, "")
}

func TestAccSecurityGroup_EmptyCreateWarnsAndStillAllowsDestroy(t *testing.T) {
	checkEmptySecurityGroup(t, cliUnderTest(t))
}

func checkEmptySecurityGroup(t *testing.T, cli string) {
	t.Helper()
	w := start(t, ownership.SecurityGroup, ownership.NoRow, ownership.Absent, ownership.TokenProof)
	w.cli = cli
	w.set(map[string]any{nameIngress: []any{}, nameEgress: []any{}})

	created := w.step()
	if created.failed() || created.action != coreCreate || created.row == nil || stateOf(t, created.row.value) != settledState {
		t.Fatalf("empty create planned %q and failed: %q %q", created.action, created.planErrs, created.applyErrs)
	}
	warns := func(messages []string) bool {
		return slices.ContainsFunc(messages, func(message string) bool {
			return strings.HasPrefix(message, "Security group has no rules")
		})
	}
	if !warns(created.planWarns) {
		t.Errorf("the empty create plan did not warn: %q", created.planWarns)
	}
	w.wantRules("the new group", w.live()["rules"], nil, nil)

	w.set(map[string]any{nameDescription: "an empty group"})
	updated := w.step()
	if updated.failed() || updated.action != coreUpdate || warns(updated.planWarns) {
		t.Errorf("the existing empty group planned %q: %q %q %q", updated.action, updated.planWarns, updated.planErrs, updated.applyErrs)
	}

	next := w.at + "-new"
	w.set(map[string]any{"id": next})
	if cli == "" {
		// The first plan still has a prior row, before the CLI replans it as a create.
		var initial coreRun
		core := w.core()
		planned, ok := core.ask(core.start(), w.row.value, w.row.private, &initial)
		if !ok || !core.replaces(planned, w.row.value) || !warns(initial.planWarns) {
			t.Errorf("the initial replacement plan had warnings %q and errors %q", initial.planWarns, initial.planErrs)
		}
	}
	replaced := w.step()
	if replaced.failed() || replaced.action != coreReplace || !warns(replaced.planWarns) {
		t.Fatalf("replacement with an empty group planned %q: %q %q %q", replaced.action, replaced.planWarns, replaced.planErrs, replaced.applyErrs)
	}
	if uid := w.liveUID(); uid != "" {
		t.Fatalf("replacement left the original group %s", uid)
	}
	w.at = next
	w.wantRules("the replacement group", w.live()["rules"], nil, nil)

	w.cell.Command = ownership.Destroy
	destroyed := w.step()
	if destroyed.failed() || destroyed.row != nil || w.liveUID() != "" {
		t.Fatalf("destroy failed: %q %q", destroyed.planErrs, destroyed.applyErrs)
	}
}
