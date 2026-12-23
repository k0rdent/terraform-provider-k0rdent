package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The API permits clusters created before binding support to omit clusterType.
// Once a read reports a binding, the configured URI alone can't confirm it.
func TestClusterActiveConfirmationBinding(t *testing.T) {
	pin := verRef(1)
	for _, tc := range []recoveryBindingCase{
		{"stable pin", pin, pin, pin, pin, false},
		{"pin disappears at confirmation", pin, pin, pin, "", true},
		{"resolved head disappears at confirmation", upgradeTypeRef, pin, pin, "", true},
		{"last binding seen at refresh", upgradeTypeRef, pin, "", "", true},
		{"first binding seen at preflight", upgradeTypeRef, "", pin, "", true},
		{"binding returns at confirmation", upgradeTypeRef, pin, "", pin, false},
		{"legacy cluster never reports a binding", upgradeTypeRef, "", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.run(t)
			checkResumeDisplayIdentity(t, got.applied)
			for _, state := range []tftypes.Value{got.plan.state, got.applied.state} {
				if ref := recoveryValue(t, state, nameClusterType); !ref.Equal(str(tc.configured)) {
					t.Errorf("cluster_type = %s, want configured URI %q", ref, tc.configured)
				}
			}
			tc.checkResult(t, got)
		})
	}
}

type recoveryBindingCase struct {
	name, configured                 string
	refresh, preflight, confirmation string
	wantError                        bool
}

func recoveryBindingAnswer(ref string) func(map[string]any) {
	return func(body map[string]any) {
		if ref == "" {
			delete(body, "clusterType")
			return
		}
		body["clusterType"] = ref
	}
}

func (tc recoveryBindingCase) run(t *testing.T) keptResult {
	t.Helper()
	p := &keptPlatform{reads: []func(map[string]any){
		func(body map[string]any) {
			creatingUnderItsCreate(body)
			recoveryBindingAnswer(tc.refresh)(body)
		},
		recoveryBindingAnswer(tc.preflight),
		recoveryBindingAnswer(tc.confirmation),
	}}
	run := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution},
		base:   map[string]tftypes.Value{nameClusterType: str(tc.configured)},
	}
	got := run.run(t, p)
	if r3Marker(t, got.plan.private) {
		t.Fatal("expected a kept create without the private wait marker")
	}
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("waiting for the cluster sent %v", writes)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gets < 3 {
		t.Fatal("apply didn't reach the active confirmation read")
	}
	return got
}

func (tc recoveryBindingCase) checkResult(t *testing.T, got keptResult) {
	t.Helper()
	result := got.applied
	errs := diagnosticErrors(result.diags)
	if tc.wantError {
		if !recoveryBindingDiagnostic(strings.Join(errs, "\n")) {
			t.Errorf("expected an error identifying the missing cluster type binding, got %v", errs)
		}
		return
	}
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, got.plan.state, result.state)
	if state := protoStateOf(t, result.state); state != settledState {
		t.Errorf("confirmed state = %q, want active", state)
	}
	resolved := recoveryValue(t, result.state, resolvedClusterType)
	if tc.confirmation != "" {
		if !resolved.Equal(str(tc.confirmation)) {
			t.Errorf("cluster_type_resolved = %s, want %q", resolved, tc.confirmation)
		}
		return
	}
	checkLegacyRecoveryBinding(t, result, resolved)
}

func checkLegacyRecoveryBinding(t *testing.T, result applied, resolved tftypes.Value) {
	t.Helper()
	if !resolved.IsNull() && !resolved.Equal(str("")) {
		t.Errorf("legacy cluster reported no binding, got cluster_type_resolved = %s", resolved)
	}
	for _, d := range result.diags {
		text := strings.ToLower(d.Summary + " " + d.Detail)
		if d.Severity == tfprotov6.DiagnosticSeverityWarning && recoveryBindingDiagnostic(text) &&
			(strings.Contains(text, "did not report") || strings.Contains(text, "omitted") || strings.Contains(text, "missing")) {
			return
		}
	}
	t.Error("expected a warning about the missing legacy binding")
}

func recoveryBindingDiagnostic(text string) bool {
	text = strings.NewReplacer("_", "", " ", "").Replace(strings.ToLower(text))
	return strings.Contains(text, "clustertype") || strings.Contains(text, "binding")
}
