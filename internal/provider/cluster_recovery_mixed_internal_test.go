package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// The configured workers count and the refresh reply both say one.
// Only the tag owner changes unless the control explicitly plans a rename.
func TestClusterRecoveryWithEdits(t *testing.T) {
	for _, phase := range []string{"active_at_preflight", "creating_at_preflight"} {
		t.Run(phase, func(t *testing.T) {
			for _, scenario := range []string{"unchanged", "planned_rename", "concurrent_rename", "missing_same_total", "missing_lower_total", "missing_after_patch"} {
				t.Run(scenario, func(t *testing.T) {
					f := &mixedRecovery{p: &keptPlatform{}, scenario: scenario, wait: phase == "creating_at_preflight"}
					f.run(t)
				})
			}
		})
	}
}

type mixedRecovery struct {
	p        *keptPlatform
	scenario string
	wait     bool
	patchAt  int
	injected bool
}

func (f *mixedRecovery) run(t *testing.T) {
	t.Helper()
	k := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
		base:   map[string]tftypes.Value{"tags": intentTags("pipeline")},
		change: map[string]tftypes.Value{"tags": intentTags("release")}}
	name := resumeOriginalDisplay
	if f.scenario == "planned_rename" {
		name = "requested rename"
		k.change[nameDisplayName] = str(name)
	}
	f.p.reads = []func(map[string]any){func(body map[string]any) { f.answer(t, body) }}
	got := k.run(t, f.p)
	f.p.mu.Lock()
	defer f.p.mu.Unlock()
	checkPreflightTags(t, got.plan.state, "release")
	if !recoveryValue(t, got.plan.state, nameDisplayName).Equal(str(name)) {
		t.Fatal("planned display_name differs from configuration")
	}
	pools := recoveryValue(t, got.plan.state, nameNodePool)
	if !recoveryValue(t, recoveryValue(t, pools, "workers"), nameNodeCount).Equal(tftypes.NewValue(tftypes.Number, 1)) {
		t.Fatal("plan lost the positive workers count")
	}
	if r3Marker(t, got.plan.private) || f.p.gets < 3 || (f.scenario != "unchanged" && !f.injected) {
		t.Fatalf("expected marker-free recovery and the intended observation, GETs=%d injected=%t", f.p.gets, f.injected)
	}
	t.Logf("GETs=%d first write after GET=%d mutations=%d", f.p.gets, f.patchAt, len(f.p.writes))
	f.checkWrites(t, name)
	checkResumeDisplayIdentity(t, got.applied)
	f.checkResult(t, got)
}

// keptPlatform calls this under its mutex for both GET and write responses.
// Only a subsequent GET can establish what persisted after the PATCH.
func (f *mixedRecovery) answer(t *testing.T, body map[string]any) {
	t.Helper()
	p := f.p
	body["tags"] = map[string]string{"team": "ml", "owner": "pipeline"}
	if len(p.writes) > 0 && f.patchAt == 0 {
		f.patchAt = p.gets
	}
	if p.gets == 1 || (f.wait && p.gets == 2) {
		creatingUnderItsCreate(body)
		return
	}
	switch f.scenario {
	case "planned_rename", "concurrent_rename":
		body["displayName"] = resumeRemoteDisplay
		f.injected = true
	case "missing_same_total", "missing_lower_total":
		// Preflight sees the pool. The confirmation and all later reads omit it.
		if p.gets >= 3 {
			body["nodePools"] = []any{}
			if f.scenario == "missing_lower_total" {
				body["nodeCount"] = 0
			}
			f.injected = true
		}
	case "missing_after_patch":
		if f.patchAt > 0 && p.gets > f.patchAt {
			body["nodePools"] = []any{}
			f.injected = true
		}
	}
	if len(p.writes) > 0 {
		mixedRecoveryEcho(t, p.writes[0], body)
	}
}

func mixedRecoveryEcho(t *testing.T, write string, body map[string]any) {
	t.Helper()
	raw, ok := strings.CutPrefix(write, http.MethodPatch+" "+identityPath+" ")
	if !ok {
		return
	}
	var patch struct {
		DisplayName *string           `json:"displayName"`
		Tags        map[string]string `json:"tags"`
	}
	if err := json.Unmarshal([]byte(raw), &patch); err != nil {
		t.Error(err)
		return
	}
	if patch.DisplayName != nil {
		body["displayName"] = *patch.DisplayName
	}
	if patch.Tags != nil {
		body["tags"] = patch.Tags
	}
}

func (f *mixedRecovery) checkWrites(t *testing.T, name string) {
	t.Helper()
	writes := f.p.writes
	switch f.scenario {
	case "concurrent_rename", "missing_same_total", "missing_lower_total":
		if len(writes) != 0 {
			t.Errorf("ambiguous recovery sent %v", writes)
		}
		return
	}
	minimum := 3
	if f.wait {
		minimum = 4
	}
	if len(writes) != 1 || f.patchAt < minimum || f.p.gets <= f.patchAt {
		t.Errorf("expected one confirmed PATCH followed by a GET, got %v", writes)
		return
	}
	tags := preflightPatchTags(t, writes[0])
	if tags["team"] != "ml" || tags["owner"] != "release" {
		t.Error("PATCH lost the requested tags")
	}
	observed := map[string]any{"displayName": resumeOriginalDisplay}
	mixedRecoveryEcho(t, writes[0], observed)
	if observed["displayName"] != name {
		t.Errorf("PATCH did not preserve the planned name %q", name)
	}
}

func (f *mixedRecovery) checkResult(t *testing.T, got keptResult) {
	t.Helper()
	result := got.applied
	errs := strings.Join(diagnosticErrors(result.diags), " ")
	switch f.scenario {
	case "unchanged", "planned_rename":
		if errs != "" || protoStateOf(t, result.state) != settledState || r3Marker(t, result.private) {
			t.Fatalf("control failed to settle: %s", errs)
		}
		conforms(t, got.plan.state, result.state)
		checkPreflightTags(t, result.state, "release")
	case "concurrent_rename":
		reason := strings.ReplaceAll(strings.ToLower(errs), "_", " ")
		if !strings.Contains(reason, "display name") {
			t.Errorf("expected a display_name refusal, got %q", errs)
		}
		if !recoveryValue(t, result.state, nameDisplayName).Equal(str(resumeRemoteDisplay)) {
			t.Error("state lost the confirmed external rename")
		}
		checkPreflightTags(t, result.state, "pipeline")
	default:
		containsAll(t, "missing configured pool", errs, "workers", "pool")
		if f.scenario != "missing_after_patch" {
			checkPreflightTags(t, result.state, "pipeline")
		}
	}
}
