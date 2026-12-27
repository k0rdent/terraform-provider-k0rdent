package provider

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	resumeOriginalDisplay = "old"
	resumeRemoteDisplay   = "renamed outside Terraform"
)

// keptRun refreshes and plans with the original name. Only the update's
// preflight and subsequent reads see the rename.
func TestClusterResumeDisplayNameDrift(t *testing.T) {
	t.Parallel()
	t.Run("unchanged", func(t *testing.T) { checkClusterResumeDisplay(t, resumeOriginalDisplay) })
	t.Run("renamed at preflight", func(t *testing.T) { checkClusterResumeDisplay(t, resumeRemoteDisplay) })
}

func runClusterResumeDisplay(t *testing.T, live string) (keptResult, []string, int, int) {
	t.Helper()
	p := &keptPlatform{}
	patchAt := 0
	p.reads = []func(map[string]any){
		func(body map[string]any) {
			if len(p.writes) > 0 {
				t.Error("write before preflight")
			}
			creatingUnderItsCreate(body)
		},
		func(body map[string]any) {
			if len(p.writes) > 0 {
				t.Error("write before settlement")
			}
			creatingUnderItsCreate(body)
			body["displayName"] = live
		},
		func(body map[string]any) {
			body["displayName"] = live
			// keptPlatform also calls this hook for the PATCH response.
			// Only a later GET can confirm that the rename took effect.
			if len(p.writes) == 1 && resumeDisplayPatch(p.writes[0]) {
				if patchAt == 0 {
					patchAt = p.gets
				}
				body["displayName"] = resumeOriginalDisplay
			}
		},
	}
	got := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}.run(t, p)
	p.mu.Lock()
	defer p.mu.Unlock()
	return got, append([]string(nil), p.writes...), patchAt, p.gets
}

func checkClusterResumeDisplay(t *testing.T, live string) {
	t.Helper()
	got, writes, patchAt, gets := runClusterResumeDisplay(t, live)
	if !recoveryValue(t, got.plan.state, nameDisplayName).Equal(str(resumeOriginalDisplay)) {
		t.Fatal("the wait plan didn't promise the original display_name")
	}
	result := got.applied
	errs := diagnosticErrors(result.diags)
	if gets < 3 || protoStateOf(t, result.state) != settledState {
		t.Fatalf("expected the original cluster to settle, got %d reads and errors %v", gets, errs)
	}
	checkResumeDisplayIdentity(t, result)
	name := recoveryValue(t, result.state, nameDisplayName)
	if len(errs) > 0 {
		if live == resumeOriginalDisplay || len(writes) != 0 || !name.Equal(str(live)) {
			t.Fatalf("refusal returned display_name %s, writes %v, errors %v", name, writes, errs)
		}
		reason := strings.ReplaceAll(strings.ToLower(strings.Join(errs, " ")), "_", " ")
		if !strings.Contains(reason, "display name") {
			t.Fatalf("unrelated refusal: %v", errs)
		}
		return
	}
	conforms(t, got.plan.state, result.state)
	if !name.Equal(str(resumeOriginalDisplay)) {
		t.Fatalf("successful apply returned display_name %s", name)
	}
	if live == resumeOriginalDisplay {
		if len(writes) != 0 {
			t.Fatalf("unchanged wait sent %v", writes)
		}
		return
	}
	if len(writes) != 1 || patchAt < 3 || gets <= patchAt {
		t.Fatalf("apply reported the original name without a confirmed repair, writes %v, PATCH after GET %d, total GETs %d", writes, patchAt, gets)
	}
}

func checkResumeDisplayIdentity(t *testing.T, got applied) {
	t.Helper()
	for key, want := range map[string]string{"id": "c1", "uid": identityHeld, nameRegion: "test", nameProject: "test", nameSelfLink: identityPath} {
		if value := recoveryValue(t, got.state, key); !value.Equal(str(want)) {
			t.Errorf("%s = %s, want %q", key, value, want)
		}
	}
	if uid := protocolPrivateUID(t, got.private); uid != identityHeld {
		t.Errorf("private UID = %q, want %q", uid, identityHeld)
	}
}

func resumeDisplayPatch(write string) bool {
	raw, ok := strings.CutPrefix(write, http.MethodPatch+" "+identityPath+" ")
	if !ok {
		return false
	}
	var body map[string]json.RawMessage
	if json.Unmarshal([]byte(raw), &body) != nil {
		return false
	}
	var name string
	if json.Unmarshal(body["displayName"], &name) != nil || name != resumeOriginalDisplay {
		return false
	}
	delete(body, "displayName")
	// The metadata writer can also send the cluster's empty tag map.
	if tags, ok := body["tags"]; ok {
		var values map[string]any
		if json.Unmarshal(tags, &values) != nil || len(values) != 0 {
			return false
		}
		delete(body, "tags")
	}
	return len(body) == 0
}

// A missing attribute is a known null. A successful wait must not hide
// a value another client set after Terraform saved the plan.
func TestClusterResumeOmittedMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ attribute, field string }{
		{nameDisplayName, "displayName"}, {nameDescription, "description"},
	} {
		t.Run(tc.attribute, func(t *testing.T) {
			p := &keptPlatform{reads: []func(map[string]any){
				func(body map[string]any) {
					creatingUnderItsCreate(body)
					delete(body, tc.field)
				},
				func(body map[string]any) {
					creatingUnderItsCreate(body)
					body[tc.field] = resumeRemoteDisplay
				},
				func(body map[string]any) { body[tc.field] = resumeRemoteDisplay },
			}}
			run := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
				base: map[string]tftypes.Value{tc.attribute: tftypes.NewValue(tftypes.String, nil)}}
			result := run.run(t, p)
			if !recoveryValue(t, result.plan.state, tc.attribute).IsNull() {
				t.Fatal("expected the plan to keep the omitted value null")
			}
			got := result.applied
			containsAll(t, "metadata drift", strings.Join(diagnosticErrors(got.diags), " "), tc.attribute, "Plan again")
			checkResumeDisplayIdentity(t, got)
			if writes := p.sent(); len(writes) != 0 {
				t.Fatalf("wait sent %v", writes)
			}
			if !recoveryValue(t, got.state, tc.attribute).Equal(str(resumeRemoteDisplay)) {
				t.Fatal("state lost the confirmed metadata")
			}
		})
	}
}
