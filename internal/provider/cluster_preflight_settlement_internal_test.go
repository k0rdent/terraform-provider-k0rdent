package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Refresh sees a kept create without the private wait marker. Preflight is
// the first read to see the active cluster and any changes to its tags.
func TestClusterPreflightSettlement(t *testing.T) {
	const original = "pipeline"
	for _, tc := range []struct {
		name, live, planned string
	}{
		{"unchanged", original, original},
		{"drift during a pure wait", "server", original},
		{"planned tag edit", "server", "release"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := keptRun{
				state:  creatingState,
				record: createRecord{UID: identityHeld, Execution: pendingExecution},
				base:   map[string]tftypes.Value{"tags": intentTags(original)},
			}
			mixed := tc.planned != original
			if mixed {
				run.change = map[string]tftypes.Value{"tags": intentTags(tc.planned)}
			}
			got := runPreflightSettlement(t, run, original, tc.live, mixed)
			checkPreflightSettlement(t, got, tc.planned, tc.live, !mixed && tc.live != original)
		})
	}
}

func checkPreflightSettlement(t *testing.T, got keptResult, planned, live string, drift bool) {
	t.Helper()
	checkPreflightTags(t, got.plan.state, planned)
	checkResumeDisplayIdentity(t, got.applied)
	if r3Marker(t, got.plan.private) || r3Marker(t, got.applied.private) {
		t.Fatal("expected recovery without a private wait marker")
	}
	if state := protoStateOf(t, got.applied.state); state != settledState {
		t.Fatalf("cluster state = %q, want active", state)
	}
	errs := diagnosticErrors(got.applied.diags)
	if drift {
		containsAll(t, "tag drift", strings.Join(errs, "\n"), tagsAllAttribute, "Plan again")
		checkPreflightTags(t, got.applied.state, live)
		return
	}
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, got.plan.state, got.applied.state)
	checkPreflightTags(t, got.applied.state, planned)
}

func checkPreflightTags(t *testing.T, state tftypes.Value, owner string) {
	t.Helper()
	want := intentTags(owner)
	checkIntentTags(t, state, want)
	if tags := recoveryValue(t, state, "tags"); !tags.Equal(want) {
		t.Errorf("tags = %s, want %s", tags, want)
	}
}

func runPreflightSettlement(t *testing.T, run keptRun, original, live string, mixed bool) keptResult {
	t.Helper()
	p := &keptPlatform{}
	patchAt := 0
	p.reads = []func(map[string]any){
		func(body map[string]any) {
			creatingUnderItsCreate(body)
			body["tags"] = map[string]string{"team": "ml", "owner": original}
		},
		func(body map[string]any) {
			body["tags"] = map[string]string{"team": "ml", "owner": live}
			// The fixture calls this hook for PATCH responses and later GETs.
			// Only the tags actually sent can change the next read.
			if mixed && len(p.writes) == 1 {
				if patchAt == 0 {
					patchAt = p.gets
				}
				body["tags"] = preflightPatchTags(t, p.writes[0])
			}
		},
	}
	got := run.run(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gets < 3 {
		t.Errorf("got %d cluster reads, want refresh, preflight and confirmation", p.gets)
	}
	if !mixed && len(p.writes) != 0 {
		t.Errorf("pure recovery sent %v", p.writes)
	}
	if mixed && (len(p.writes) != 1 || patchAt < 3 || p.gets <= patchAt) {
		t.Errorf("expected one PATCH after confirmation and a later GET, got %v after %d of %d reads", p.writes, patchAt, p.gets)
	}
	return got
}

func preflightPatchTags(t *testing.T, write string) map[string]string {
	t.Helper()
	raw, ok := strings.CutPrefix(write, http.MethodPatch+" "+identityPath+" ")
	var body struct {
		Tags map[string]string `json:"tags"`
	}
	if !ok || json.Unmarshal([]byte(raw), &body) != nil || body.Tags == nil {
		t.Errorf("expected the planned cluster tag PATCH, got %s", write)
	}
	return body.Tags
}
