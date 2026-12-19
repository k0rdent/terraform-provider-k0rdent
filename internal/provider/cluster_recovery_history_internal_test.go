package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type clusterBindingHistory struct {
	name                         string
	poll, readback, confirmation string
	edit, refuse                 bool
}

func TestClusterRecoveryBindingHistory(t *testing.T) {
	pin := verRef(1)
	for _, tc := range []clusterBindingHistory{
		{name: "legacy cluster never reports a binding"},
		{name: "binding first seen in poll stays present", poll: pin, readback: pin},
		{name: "binding seen only in poll", poll: pin, refuse: true},
		{name: "binding first seen at readback survives tag edit", edit: true, readback: pin, confirmation: pin},
		{name: "binding lost before tag edit", edit: true, readback: pin, refuse: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run(t)
			checkResumeDisplayIdentity(t, got.applied)
			if state := protoStateOf(t, got.applied.state); state != settledState {
				t.Errorf("confirmed cluster state = %q, want active", state)
			}
			if !r3Marker(t, got.plan.private) || recoveryValue(t, got.plan.state, resolvedClusterType).IsKnown() {
				t.Fatal("expected an unfinished create with an unresolved binding")
			}
			tc.checkResult(t, got)
		})
	}
}

func (tc clusterBindingHistory) run(t *testing.T) keptResult {
	t.Helper()
	run := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution},
		legacy: map[string][]byte{r3UnsettledKey: []byte("true")},
		base:   map[string]tftypes.Value{nameClusterType: str(upgradeTypeRef), "tags": intentTags(initialTagOwner)},
	}
	if tc.edit {
		run.change = map[string]tftypes.Value{"tags": intentTags(updatedTagOwner)}
	}
	p := &keptPlatform{}
	patchAfter := 0
	answer := func(ref string, creating bool) func(map[string]any) {
		return bindingHistoryAnswer(t, p, &patchAfter, ref, creating)
	}
	p.reads = []func(map[string]any){
		answer("", true),           // refresh
		answer("", true),           // preflight
		answer(tc.poll, false),     // active poll
		answer(tc.readback, false), // recovery readback
	}
	if tc.edit {
		p.reads = append(p.reads, answer(tc.confirmation, false))
	}
	if tc.edit && !tc.refuse {
		active := answer(tc.confirmation, false)
		// Ownership check, PATCH, scale check, update poll, final readback.
		p.reads = append(p.reads, active, active, active, active)
	}
	got := run.run(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gets != len(p.reads) {
		t.Errorf("got %d cluster GETs, want %d. Diagnostics: %s", p.gets, len(p.reads), protoDiagText(got.applied.diags))
	}
	if tc.edit && !tc.refuse {
		if len(p.writes) != 1 || patchAfter != 6 {
			t.Errorf("expected one tag PATCH after GET 6, got %v after GET %d", p.writes, patchAfter)
		}
	} else if len(p.writes) != 0 {
		t.Errorf("unexpected writes during recovery: %v", p.writes)
	}
	return got
}

func bindingHistoryAnswer(t *testing.T, p *keptPlatform, patchAfter *int, ref string, creating bool) func(map[string]any) {
	return func(body map[string]any) {
		if creating {
			creatingUnderItsCreate(body)
		}
		recoveryBindingAnswer(ref)(body)
		body["tags"] = map[string]string{"team": "ml", "owner": initialTagOwner}
		// The PATCH response reuses the current GET hook.
		if len(p.writes) == 1 {
			if *patchAfter == 0 {
				*patchAfter = p.gets
			}
			body["tags"] = preflightPatchTags(t, p.writes[0])
		}
	}
}

func (tc clusterBindingHistory) checkResult(t *testing.T, got keptResult) {
	t.Helper()
	owner := initialTagOwner
	if tc.edit {
		owner = updatedTagOwner
	}
	checkPreflightTags(t, got.plan.state, owner)
	result := got.applied
	errs := diagnosticErrors(result.diags)
	if tc.refuse {
		checkPreflightTags(t, result.state, initialTagOwner)
		if !recoveryBindingDiagnostic(strings.Join(errs, "\n")) {
			t.Errorf("expected an error identifying the missing binding, got %v", errs)
		}
		return
	}
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, got.plan.state, result.state)
	checkPreflightTags(t, result.state, owner)
	if r3Marker(t, result.private) {
		t.Error("successful recovery left the create unfinished")
	}
	resolved := recoveryValue(t, result.state, resolvedClusterType)
	if tc.readback == "" {
		checkLegacyRecoveryBinding(t, result, resolved)
	} else if !resolved.Equal(str(tc.readback)) {
		t.Errorf("confirmed binding = %s, want %q", resolved, tc.readback)
	}
}
