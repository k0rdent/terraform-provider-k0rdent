package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestAliasDeleteIOFailureCanBeRetried(t *testing.T) {
	run := newRenameRun(t, ownership.Network)
	meta := &Meta{command: thisCommand(), Endpoint: run.w.p.url}
	ctx := context.WithValue(t.Context(), aliasApplyKey{}, meta)
	alias := aliasApplyFor(ctx, run.uid)
	if alias.root == nil {
		t.Skip("the test runner has no shared alias directory")
	}
	if err := alias.root.Remove(alias.dir); err != nil {
		t.Fatal(err)
	}
	if err := alias.root.WriteFile(alias.dir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := alias.root.RemoveAll(alias.dir); err != nil {
			t.Error(err)
		}
	}()

	first := run.deleteWithin(ctx)
	if errors := diagnosticErrors(first.diags); len(errors) != 1 || !strings.HasPrefix(errors[0], "Could not check for a takeover by another provider alias:") {
		t.Errorf("delete errors = %v", errors)
	}
	if mark, _ := aliasMoveStoppedKey.get(ctx, rawPrivate(first.private)); mark {
		t.Error("an I/O failure recorded a move that never happened")
	}
	if gone := first.state.IsNull(); gone {
		t.Fatal("refused delete lost its row")
	}
	if err := alias.root.Remove(alias.dir); err != nil {
		t.Fatal(err)
	}
	run.old.value, run.old.private = first.state, first.private
	run.drops = run.p.planDelete(run.old)
	retry := run.deleteWithin(ctx)
	if errors := diagnosticErrors(retry.diags); len(errors) != 0 || !retry.state.IsNull() {
		t.Errorf("retry did not delete the row: %v", errors)
	}
}
