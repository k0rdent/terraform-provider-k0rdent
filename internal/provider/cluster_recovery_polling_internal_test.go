package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	markedPollOriginal = "/v1/regions/test/compute/cluster-types/test"
	markedPollOther    = "/v1/regions/test/compute/cluster-types/other"
)

// With an active preflight, only the private marker requires another poll.
// The creating preflight exercises the same readback after an ordinary wait.
func runMarkedPoll(t *testing.T, preflight string, poll, final func(map[string]any)) keptResult {
	t.Helper()
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate,
		func(body map[string]any) {
			if preflight == creatingState {
				creatingUnderItsCreate(body)
			}
		},
		poll,
		final,
	}}
	run := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution},
		legacy: map[string][]byte{r3UnsettledKey: []byte("true")},
	}
	got := run.run(t, p)
	if !r3Marker(t, got.plan.private) {
		t.Fatal("the plan lost the unfinished create marker")
	}
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("a pure wait sent %v", writes)
	}
	p.mu.Lock()
	reads := p.gets
	p.mu.Unlock()
	if reads != 4 {
		t.Fatalf("got %d cluster GETs, want refresh, preflight, active poll and final readback. Diagnostics: %s", reads, protoDiagText(got.applied.diags))
	}
	checkResumeDisplayIdentity(t, got.applied)
	if state := protoStateOf(t, got.applied.state); state != settledState {
		t.Errorf("final state = %q, want active", state)
	}
	return got
}

func checkMarkedPollResult(t *testing.T, got keptResult, marked bool, refusal ...string) {
	t.Helper()
	if actual := r3Marker(t, got.applied.private); actual != marked {
		t.Errorf("create_unsettled = %t, want %t", actual, marked)
	}
	errs := diagnosticErrors(got.applied.diags)
	if len(refusal) == 0 {
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		conforms(t, got.plan.state, got.applied.state)
		return
	}
	if len(errs) != 1 {
		t.Fatalf("expected one refusal, got %v", errs)
	}
	containsAll(t, "readback refusal", errs[0], refusal...)
}

func TestMarkedPollMissingPool(t *testing.T) {
	present := func(map[string]any) {}
	absent := func(total int) func(map[string]any) {
		return func(body map[string]any) {
			body["nodePools"] = []any{}
			body["nodeCount"] = total
		}
	}
	for _, preflight := range []string{creatingState, settledState} {
		for _, tc := range []struct {
			name        string
			poll, final func(map[string]any)
			total       int
			missing     bool
		}{
			{"stable", present, present, 1, false},
			{"missing with unchanged total", present, absent(1), 1, true},
			{"missing with lower total", present, absent(0), 0, true},
			{"pool returns at readback", absent(0), present, 1, false},
		} {
			t.Run(preflight+"/"+tc.name, func(t *testing.T) {
				got := runMarkedPoll(t, preflight, tc.poll, tc.final)
				checkMarkedPollCounts(t, got, tc.total)
				if tc.missing {
					checkMarkedPollResult(t, got, true, "omitted pool", "workers", "Plan again")
				} else {
					checkMarkedPollResult(t, got, false)
				}
			})
		}
	}
}

func checkMarkedPollCounts(t *testing.T, got keptResult, wantTotal int) {
	t.Helper()
	state := got.applied.state
	if total := recoveryValue(t, state, nameNodeCount); !total.Equal(tftypes.NewValue(tftypes.Number, wantTotal)) {
		t.Errorf("confirmed total = %s, want %d", total, wantTotal)
	}
	for _, s := range []tftypes.Value{got.plan.state, state} {
		pool := recoveryValue(t, recoveryValue(t, s, nameNodePool), "workers")
		if n := recoveryValue(t, pool, nameNodeCount); !n.Equal(tftypes.NewValue(tftypes.Number, 1)) {
			t.Errorf("workers count = %s, want 1", n)
		}
	}
}

func TestMarkedPollClusterTypeBinding(t *testing.T) {
	original := func(map[string]any) {}
	other := func(body map[string]any) { body["clusterType"] = markedPollOther }
	for _, preflight := range []string{creatingState, settledState} {
		for _, tc := range []struct {
			name        string
			poll, final func(map[string]any)
			want        string
		}{
			{"stable", original, original, markedPollOriginal},
			{"changed at readback", original, other, markedPollOther},
			{"restored at readback", other, original, markedPollOriginal},
		} {
			t.Run(preflight+"/"+tc.name, func(t *testing.T) {
				got := runMarkedPoll(t, preflight, tc.poll, tc.final)
				checkMarkedPollBinding(t, got, tc.want)
				if tc.want == markedPollOther {
					checkMarkedPollResult(t, got, false, "cluster_type", "Plan again")
				} else {
					checkMarkedPollResult(t, got, false)
				}
			})
		}
	}
}

func checkMarkedPollBinding(t *testing.T, got keptResult, want string) {
	t.Helper()
	if planned := recoveryValue(t, got.plan.state, nameClusterType); !planned.Equal(str(markedPollOriginal)) {
		t.Fatalf("planned cluster_type = %s, want %s", planned, markedPollOriginal)
	}
	if actual := recoveryValue(t, got.applied.state, nameClusterType); !actual.Equal(str(want)) {
		t.Errorf("confirmed cluster_type = %s, want %s", actual, want)
	}
}
