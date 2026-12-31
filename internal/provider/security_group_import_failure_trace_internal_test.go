package provider

import (
	"net/http"
	"reflect"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/ownership"
)

func TestSecurityGroupImportFailureTrace(t *testing.T) {
	t.Parallel()
	failedCreate := start(t, ownership.SecurityGroup, ownership.UnfinishedRow, ownership.FailedUnknown, ownership.TokenProof)
	failedChange := start(t, ownership.SecurityGroup, ownership.ReadyRow, ownership.Ready, ownership.TokenProof)
	failedChange.p.must(http.MethodPatch, failedChange.path(), map[string]any{"displayName": markCreateFails})
	failedChange.p.await(failedChange.path(), failedState)

	first := failedCreate.p.must(http.MethodGet, failedCreate.path(), nil)
	later := failedChange.p.must(http.MethodGet, failedChange.path(), nil)
	if !reflect.DeepEqual(first, later) || first["state"] != failedState {
		t.Fatalf("failure responses differ: create=%v change=%v", first, later)
	}
	t.Logf("identical GET responses after failed create and after active then failed PATCH: %v", first)

	kept := failedCreate.apply()
	if len(kept.planErrs) != 0 || len(kept.applyErrs) == 0 || failedCreate.sent() != "" {
		t.Fatalf("original state did not refuse the failed create: %+v, writes %s", kept, failedCreate.sent())
	}
	t.Logf("original row: plan %s, apply refused with zero writes: %q", kept.action, kept.applyErrs)

	failedCreate.row = failedCreate.imported()
	failedChange.row = failedChange.imported()
	if !failedCreate.row.value.Equal(failedChange.row.value) ||
		!reflect.DeepEqual(failedCreate.row.private, failedChange.row.private) {
		t.Fatal("the imports exposed different resource or private states")
	}
	for _, w := range []*ownedWorld{failedCreate, failedChange} {
		w.p.forget()
		got := w.apply()
		if got.failed() || w.sent() != "update" || w.p.patched["rules"] == nil ||
			got.row == nil || stateOf(t, got.row.value) != settledState {
			t.Fatalf("after import: plan %s, PATCH %v, errors %q %q", got.action, w.p.patched, got.planErrs, got.applyErrs)
		}
		t.Logf("after import: plan %s, PATCH %v, state active", got.action, w.p.patched)
	}
}
