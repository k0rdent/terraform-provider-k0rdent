package provider

import (
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type confirmationSizes struct {
	ceilingGiB int
	workers    int
}

func TestClusterConfirmationDrift(t *testing.T) {
	for _, tc := range []struct {
		name              string
		planned, observed confirmationSizes
	}{
		{"stable storage", confirmationSizes{100, 1}, confirmationSizes{100, 1}},
		{"higher live ceiling", confirmationSizes{100, 1}, confirmationSizes{500, 1}},
		{"lower live ceiling", confirmationSizes{500, 1}, confirmationSizes{100, 1}},
		{"stable pool", confirmationSizes{500, 2}, confirmationSizes{500, 2}},
		{"larger pool", confirmationSizes{500, 2}, confirmationSizes{500, 3}},
		{"smaller pool", confirmationSizes{500, 2}, confirmationSizes{500, 1}},
		{"empty pool", confirmationSizes{500, 2}, confirmationSizes{500, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runClusterConfirmation(t, tc.planned, tc.observed)
			checkConfirmationSizes(t, got.plan.state, tc.planned)
			checkResumeDisplayIdentity(t, got.applied)
			checkConfirmationSizes(t, got.applied.state, tc.observed)
			if total := recoveryValue(t, got.applied.state, nameNodeCount); !total.Equal(tftypes.NewValue(tftypes.Number, tc.observed.workers)) {
				t.Errorf("cluster node count = %s, want %d", total, tc.observed.workers)
			}
			checkConfirmationResult(t, got, tc.planned, tc.observed)
		})
	}
}

func (s confirmationSizes) answer(body map[string]any) {
	body["storage"] = map[string]any{"ceilingGiB": s.ceilingGiB}
	body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": s.workers}}
	body["nodeCount"] = s.workers
}

func runClusterConfirmation(t *testing.T, planned, observed confirmationSizes) keptResult {
	t.Helper()
	// Refresh and active preflight agree with the configuration. Only the
	// confirmation and subsequent reads report the new values.
	p := &keptPlatform{reads: []func(map[string]any){
		func(body map[string]any) {
			creatingUnderItsCreate(body)
			planned.answer(body)
		},
		planned.answer,
		observed.answer,
	}}
	run := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution},
		base: map[string]tftypes.Value{
			nameStorageCeiling: tftypes.NewValue(tftypes.Number, planned.ceilingGiB),
			nameNodePool:       workersValue(planned.workers),
		},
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
		t.Fatalf("got %d cluster reads, want refresh, preflight and confirmation", p.gets)
	}
	return got
}

func checkConfirmationSizes(t *testing.T, state tftypes.Value, want confirmationSizes) {
	t.Helper()
	if ceiling := recoveryValue(t, state, nameStorageCeiling); !ceiling.Equal(tftypes.NewValue(tftypes.Number, want.ceilingGiB)) {
		t.Errorf("storage ceiling = %s, want %d GiB", ceiling, want.ceilingGiB)
	}
	pool := recoveryValue(t, recoveryValue(t, state, nameNodePool), "workers")
	if count := recoveryValue(t, pool, nameNodeCount); !count.Equal(tftypes.NewValue(tftypes.Number, want.workers)) {
		t.Errorf("workers node count = %s, want %d", count, want.workers)
	}
}

func checkConfirmationResult(t *testing.T, got keptResult, planned, observed confirmationSizes) {
	t.Helper()
	if state := protoStateOf(t, got.applied.state); state != settledState {
		t.Errorf("confirmed state = %q, want active", state)
	}
	errs := diagnosticErrors(got.applied.diags)
	if planned == observed {
		if len(errs) != 0 {
			t.Fatal(errs)
		}
		conforms(t, got.plan.state, got.applied.state)
		return
	}
	text := strings.ReplaceAll(strings.ToLower(strings.Join(errs, "\n")), "_", " ")
	if planned.ceilingGiB != observed.ceilingGiB {
		containsAll(t, "storage drift error", text, "storage", "ceiling")
	} else if !strings.Contains(text, "pool") && !strings.Contains(text, "node count") {
		t.Errorf("expected an error identifying the changed worker count, got %v", errs)
	}
}

func confirmWithoutWrites(t *testing.T, run keptRun, p *keptPlatform) keptResult {
	t.Helper()
	got := run.run(t, p)
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("waiting sent %v", writes)
	}
	checkResumeDisplayIdentity(t, got.applied)
	return got
}

func checkConfirmationGroups(t *testing.T, got keptResult, before, after []string, omitted bool) {
	t.Helper()
	plan := recoveryValue(t, got.plan.state, nameSecurityGroups)
	if omitted && plan.IsKnown() || !omitted && !plan.Equal(stringList(before...)) {
		t.Fatalf("planned groups = %s", plan)
	}
	if groups := recoveryValue(t, got.applied.state, nameSecurityGroups); !groups.Equal(stringList(after...)) {
		t.Errorf("recorded groups = %s, want %v", groups, after)
	}
}

func TestClusterConfirmationGroups(t *testing.T) {
	for _, tc := range []struct {
		name           string
		before, after  []string
		omitted, drift bool
	}{
		{"unchanged", []string{"a"}, []string{"a"}, false, false},
		{"changed", []string{"a"}, []string{"b"}, false, true},
		{"reordered", []string{"a", "b"}, []string{"b", "a"}, false, true},
		{"empty", []string{}, []string{"b"}, false, true},
		{"computed", []string{"a"}, []string{"b"}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := func(body map[string]any) { body["securityGroups"] = tc.before }
			p := &keptPlatform{reads: []func(map[string]any){
				func(body map[string]any) { creatingUnderItsCreate(body); before(body) },
				before, func(body map[string]any) { body["securityGroups"] = tc.after },
			}}
			run := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}
			if !tc.omitted {
				run.base = map[string]tftypes.Value{nameSecurityGroups: stringList(tc.before...)}
			}
			got := confirmWithoutWrites(t, run, p)
			checkConfirmationGroups(t, got, tc.before, tc.after, tc.omitted)
			errs := diagnosticErrors(got.applied.diags)
			if tc.drift {
				containsAll(t, "changed groups", strings.Join(errs, "\n"), nameSecurityGroups)
			} else if len(errs) > 0 {
				t.Fatal(errs)
			}
		})
	}
}

func TestClusterConfirmationMissingPool(t *testing.T) {
	for _, tc := range []struct {
		name    string
		total   int
		recover bool
	}{
		{"same total", 1, false},
		{"lower total", 0, false},
		{"pool returns", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			absent := func(body map[string]any) { body["nodePools"] = []any{}; body["nodeCount"] = tc.total }
			present := func(map[string]any) {}
			before, after := present, absent
			if tc.recover {
				before, after = after, before
			}
			p := &keptPlatform{reads: []func(map[string]any){creatingUnderItsCreate, before, after}}
			run := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}
			got := confirmWithoutWrites(t, run, p)
			if total := recoveryValue(t, got.applied.state, nameNodeCount); !total.Equal(tftypes.NewValue(tftypes.Number, tc.total)) {
				t.Errorf("confirmed total = %s, want %d", total, tc.total)
			}
			errs := diagnosticErrors(got.applied.diags)
			if tc.recover {
				if len(errs) > 0 {
					t.Fatal(errs)
				}
				return
			}
			containsAll(t, "missing pool", strings.Join(errs, "\n"), "workers", "pool")
		})
	}
}

func TestClusterConfirmationBinding(t *testing.T) {
	const other = "/v1/regions/test/compute/cluster-types/other"
	p := &keptPlatform{reads: []func(map[string]any){
		creatingUnderItsCreate, func(map[string]any) {}, func(body map[string]any) { body["clusterType"] = other },
	}}
	run := keptRun{state: creatingState, record: createRecord{UID: identityHeld, Execution: pendingExecution}}
	got := confirmWithoutWrites(t, run, p)
	planned := recoveryValue(t, got.plan.state, nameClusterType)
	if !planned.Equal(str("/v1/regions/test/compute/cluster-types/test")) {
		t.Fatalf("planned cluster type = %s", planned)
	}
	if actual := recoveryValue(t, got.applied.state, nameClusterType); !actual.Equal(str(other)) {
		t.Errorf("confirmed cluster type = %s, want %s", actual, other)
	}
	containsAll(t, "changed binding", strings.Join(diagnosticErrors(got.applied.diags), "\n"), "cluster_type")
}
