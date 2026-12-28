package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// Refresh sees two workers. Only an explicit resize may change that count.
func TestClusterRecoveryResizesOnlyWhenPlanned(t *testing.T) {
	for _, tc := range []struct {
		name          string
		planned, live int
		afterPatch    bool
	}{
		{"tags only", 2, 2, false},
		{"planned growth", 3, 2, false},
		{"planned reduction", 1, 2, false},
		{"concurrent growth", 2, 3, false},
		{"concurrent reduction", 2, 1, false},
		{"growth after tag patch", 2, 3, true},
		{"reduction after tag patch", 2, 1, true},
		{"growth past a planned growth", 3, 5, false},
		{"growth past a planned growth after tag patch", 3, 5, true},
		{"reduction past a planned reduction", 1, 0, false},
		{"growth before a planned reduction after tag patch", 1, 4, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &keptPlatform{}
			f := &recoveryWorkerCounts{p: p, live: tc.live, afterPatch: tc.afterPatch}
			p.reads = []func(map[string]any){func(body map[string]any) { f.answer(t, body) }}
			run := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution},
				base:   map[string]tftypes.Value{"tags": intentTags("pipeline"), nameNodePool: workersValue(2)},
				change: map[string]tftypes.Value{"tags": intentTags("release")}}
			if tc.planned != 2 {
				run.change[nameNodePool] = workersValue(tc.planned)
			}
			got := run.run(t, p)
			p.mu.Lock()
			defer p.mu.Unlock()
			checkPreflightTags(t, got.plan.state, "release")
			checkRecoveryWorkers(t, got.plan.state, tc.planned)
			if !f.observed || r3Marker(t, got.plan.private) {
				t.Fatal("expected a kept create and an active confirmation")
			}
			f.checkRequests(t, tc.planned)
			checkResumeDisplayIdentity(t, got.applied)
			f.checkOutcome(t, got)
		})
	}
}

type recoveryWorkerCounts struct {
	p                    *keptPlatform
	live                 int
	afterPatch, observed bool
	patchAt, scaleAt     int
}

// The third GET confirms the active cluster. A PATCH response reuses the
// preceding GET number, so late drift starts on the next GET.
func (f *recoveryWorkerCounts) showLiveCount() bool {
	if f.p.gets < 3 {
		return false
	}
	return !f.afterPatch || (f.patchAt > 0 && f.p.gets > f.patchAt)
}

func (f *recoveryWorkerCounts) answer(t *testing.T, body map[string]any) {
	t.Helper()
	p := f.p
	body["tags"] = map[string]string{"team": "ml", "owner": "pipeline"}
	if p.gets == 1 {
		creatingUnderItsCreate(body)
	}
	count := 2
	if f.showLiveCount() {
		count = f.live
		f.observed = true
	}
	if len(p.writes) > 0 && f.patchAt == 0 {
		f.patchAt = p.gets
	}
	if f.patchAt > 0 {
		body["tags"] = preflightPatchTags(t, p.writes[0])
	}
	if len(p.writes) > 1 {
		if f.scaleAt == 0 {
			f.scaleAt = p.gets
		}
		count = recoveryScaleTarget(t, p.writes[1])
	}
	body["nodeCount"] = count
	body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": count}}
}

func recoveryScaleTarget(t *testing.T, raw string) int {
	t.Helper()
	var req k0rdent.ClusterScaleRequest
	data, ok := strings.CutPrefix(raw, "POST "+identityPath+"/scale ")
	if !ok || json.Unmarshal([]byte(data), &req) != nil || len(req.NodePools) != 1 || req.NodePools[0].Id != "workers" {
		t.Error("expected a single workers scale target")
		return -1
	}
	return req.NodePools[0].NodeCount
}

func checkRecoveryWorkers(t *testing.T, state tftypes.Value, want int) {
	t.Helper()
	pool := recoveryValue(t, recoveryValue(t, state, nameNodePool), "workers")
	if got := recoveryValue(t, pool, nameNodeCount); !got.Equal(tftypes.NewValue(tftypes.Number, want)) {
		t.Errorf("workers = %s, want %d", got, want)
	}
}

func (f *recoveryWorkerCounts) checkRequests(t *testing.T, planned int) {
	t.Helper()
	writes := f.p.writes
	if f.live != 2 && !f.afterPatch {
		if len(writes) != 0 {
			t.Errorf("count drift before PATCH triggered writes %v", writes)
		}
		return
	}
	if f.patchAt < 3 || f.p.gets <= f.patchAt {
		t.Fatal("expected a PATCH after confirmation and a later GET")
	}
	if tags := preflightPatchTags(t, writes[0]); tags["owner"] != "release" || tags["team"] != "ml" {
		t.Error("wrong tag edit")
	}
	if planned == 2 || f.live != 2 {
		if len(writes) != 1 {
			t.Errorf("want the tags alone, got %v", writes)
		}
		return
	}
	if len(writes) != 2 || f.scaleAt <= f.patchAt || f.p.gets <= f.scaleAt {
		t.Fatalf("expected PATCH then confirmed scale, got %v", writes)
	}
}

func (f *recoveryWorkerCounts) checkOutcome(t *testing.T, got keptResult) {
	t.Helper()
	result := got.applied
	errs := diagnosticErrors(result.diags)
	if f.live == 2 {
		if len(errs) != 0 || protoStateOf(t, result.state) != settledState || r3Marker(t, result.private) {
			t.Fatalf("control failed: %v", errs)
		}
		conforms(t, got.plan.state, result.state)
		checkPreflightTags(t, result.state, "release")
		return
	}
	reason := strings.ToLower(strings.Join(errs, " "))
	if !strings.Contains(reason, "pool") && !strings.Contains(reason, "workers") && !strings.Contains(reason, "node_count") {
		t.Errorf("expected a count drift error, got %v", errs)
	}
	checkRecoveryWorkers(t, result.state, f.live)
	wantOwner := "pipeline"
	if f.afterPatch {
		wantOwner = "release"
	}
	checkPreflightTags(t, result.state, wantOwner)
}
