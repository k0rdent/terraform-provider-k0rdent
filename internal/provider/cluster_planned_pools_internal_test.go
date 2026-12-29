package provider

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// secondEdits are the other changes an update can carry beside a new size. Each
// makes the apply write to the cluster, or read it again, before it scales.
func secondEdits(t *testing.T) map[string]func(size int) map[string]tftypes.Value {
	t.Helper()
	only := func(name string, value tftypes.Value) func(int) map[string]tftypes.Value {
		return func(size int) map[string]tftypes.Value {
			return map[string]tftypes.Value{nameNodePool: workersValue(size), name: value}
		}
	}
	text := func(kind tftypes.Type, v any) tftypes.Value { return tftypes.NewValue(kind, v) }
	return map[string]func(int) map[string]tftypes.Value{
		"storage":      only(nameStorageCeiling, text(tftypes.Number, 200)),
		"groups":       only(nameSecurityGroups, text(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("sg-ours")})),
		"display name": only(nameDisplayName, str("renamed")),
		"tags":         only("tags", text(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"team": str("a")})),
		"version":      only(nameClusterType, str(verRef(4))),
		"token":        only("create_token", str("a-later-token")),
		"labels": func(size int) map[string]tftypes.Value {
			return map[string]tftypes.Value{nameNodePool: labelledWorkers(t, size)}
		},
	}
}

func labelledWorkers(t *testing.T, size int) tftypes.Value {
	t.Helper()
	var pool map[string]tftypes.Value
	if err := clusterPoolTFValue(size).As(&pool); err != nil {
		t.Fatal(err)
	}
	pool[nameLabels] = tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{"role": str("q")})
	return tftypes.NewValue(tftypes.Map{ElementType: clusterPoolTFType()}, map[string]tftypes.Value{
		"workers": tftypes.NewValue(clusterPoolTFType(), pool),
	})
}

// planBeside interrupts an apply that started resizing a settled pool. While
// the platform continues resizing, it plans another size change
// alongside a separate edit.
func planBeside(t *testing.T, from int, edit map[string]tftypes.Value) stoppedApply {
	t.Helper()
	s := planOverRunningScale(t, "", from, 1, from)
	s.run.config = withValues(t, s.run.config, edit)
	s.plan = s.run.plan(s.prior, s.plan.private)
	return s
}

// scalesSent lists the scale requests the platform accepted.
func (f *savedClusterFixture) scalesSent() []string {
	return slices.DeleteFunc(slices.Clone(f.sent), func(w string) bool { return !strings.Contains(w, "=") })
}

// landings lists the points during the next apply when an
// earlier resize can finish.
var landings = map[string]func(f *savedClusterFixture, land func()){
	"before the apply":        func(_ *savedClusterFixture, land func()) { land() },
	"at the first read":       func(f *savedClusterFixture, land func()) { f.platform.interrupt = land },
	"at the second read":      landsAfter(1),
	"while the apply waits":   landsAfter(12),
	"after a long time there": landsAfter(40),
}

func landsAfter(reads int) func(*savedClusterFixture, func()) {
	return func(f *savedClusterFixture, land func()) {
		f.platform.readsBeforeInterrupt, f.platform.interrupt = reads, land
	}
}

// TestStoppedScalePastTheNewSizeIsNeverTurnedBack checks that apply skips a
// resize if the earlier operation passes the new target. Reaching the target
// would reverse the planned direction.
func TestStoppedScalePastTheNewSizeIsNeverTurnedBack(t *testing.T) {
	t.Parallel()
	for edit, set := range secondEdits(t) {
		for _, size := range []struct {
			name               string
			from, landed, then int
		}{{"growth", 2, 5, 3}, {"shrink", 6, 2, 4}} {
			for when, lands := range landings {
				t.Run(edit+"/"+size.name+"/"+when, func(t *testing.T) {
					t.Parallel()
					s := planBeside(t, size.from, set(size.then))
					lands(s.fixture, func() { s.fixture.settleOn(stoppedStep, 1, size.landed) })
					s.sendsNoScale(t, size.landed)
				})
			}
		}
	}
}

// TestSomebodyElsesScaleIsNeverUndone simulates another caller resizing the
// cluster after the earlier operation reaches an intermediate size.
func TestSomebodyElsesScaleIsNeverUndone(t *testing.T) {
	t.Parallel()
	for edit, set := range secondEdits(t) {
		for _, size := range []struct {
			name                       string
			from, landed, then, theirs int
		}{{"past a growth", 2, 3, 4, 7}, {"on the way", 2, 3, 5, 4}, {"past a shrink", 6, 4, 3, 1}, {"back before a shrink", 6, 4, 3, 8}} {
			land := func(s stoppedApply) { s.fixture.settleOn(stoppedStep, 1, size.landed) }
			other := func(s stoppedApply) { s.fixture.settleOn("another", 1, size.theirs) }
			for when, lands := range landings {
				t.Run(edit+"/"+size.name+"/"+when, func(t *testing.T) {
					t.Parallel()
					s := planBeside(t, size.from, set(size.then))
					lands(s.fixture, func() { other(s) })
					s.sendsNoScale(t, size.theirs)
				})
			}
			if edit == "version" || edit == "token" {
				continue // Nothing is patched before the scale.
			}
			t.Run(edit+"/"+size.name+"/between two writes", func(t *testing.T) {
				t.Parallel()
				s := planBeside(t, size.from, set(size.then))
				land(s)
				s.fixture.afterPatch = func() { other(s) }
				s.sendsNoScale(t, size.theirs)
				if s.fixture.patches != 1 {
					t.Errorf("the apply sent %d patches, want the one before the other scale", s.fixture.patches)
				}
			})
		}
	}
}

func (s stoppedApply) sendsNoScale(t *testing.T, live int) {
	t.Helper()
	got := s.run.apply(t.Context(), s.prior, s.plan)
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !strings.Contains(strings.ToLower(errs[0]), "plan again") {
		t.Errorf("want one error that asks for a new plan, got %v", errs)
	}
	if sent := s.fixture.scalesSent(); len(sent) != 0 || s.fixture.upgrades != 0 {
		t.Errorf("the apply sent scales %v and %d upgrades, want none", sent, s.fixture.upgrades)
	}
	if s.fixture.workers != live {
		t.Errorf("the pool has %d workers, want the %d it had", s.fixture.workers, live)
	}
}

// TestStoppedScaleFinishesBesideAnotherEdit checks that one apply finishes
// both edits with a single resize request when the earlier resize stops
// short of the target.
func TestStoppedScaleFinishesBesideAnotherEdit(t *testing.T) {
	t.Parallel()
	for edit, set := range secondEdits(t) {
		for _, size := range []struct {
			name               string
			from, landed, then int
			want               []string
		}{
			{"growth", 2, 3, 4, []string{"workers=4"}},
			{"shrink", 6, 4, 3, []string{"workers=3"}},
			{"already there", 2, 3, 3, nil},
		} {
			for when, lands := range landings {
				t.Run(edit+"/"+size.name+"/"+when, func(t *testing.T) {
					t.Parallel()
					s := planBeside(t, size.from, set(size.then))
					lands(s.fixture, func() { s.fixture.settleOn(stoppedStep, 1, size.landed) })
					version, upgrades := 1, 0
					if edit == "version" {
						version, upgrades = 4, 2
					}
					s.finishes(t, version, upgrades, size.then)
					sent := s.fixture.scalesSent()
					if edit == "token" && size.want == nil && len(sent) == 1 {
						sent = nil // A request for the size it already has. The platform answers 422.
					}
					if !slices.Equal(sent, size.want) {
						t.Errorf("the apply sent scales %v, want %v", sent, size.want)
					}
				})
			}
		}
	}
}

// TestNoPoolIsScaledWhenAnotherOneMoved checks both pools when an earlier
// operation resizes one and another caller resizes the other. A conflict in
// either pool must block both resizes.
func TestNoPoolIsScaledWhenAnotherOneMoved(t *testing.T) {
	storage := tftypes.NewValue(tftypes.Number, 200)
	for _, tc := range []struct {
		name                  string
		workers, gpu          int // The new sizes, from two each.
		landed, theirs        int // workers after the first resize, GPUs after the other caller's
		wantScales, wantStale bool
	}{
		{"both grow and one landed past", 3, 4, 5, 2, false, true},
		{"both grow and somebody took the other past", 4, 3, 3, 6, false, true},
		{"one grows, one shrinks and somebody took it past", 4, 1, 3, 5, false, true},
		{"somebody moved it part of the way", 4, 5, 3, 3, false, true},
		{"both on the way", 4, 3, 3, 2, true, false},
		{"one grows and one shrinks", 4, 1, 3, 2, true, false},
	} {
		for when, lands := range landings {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				run, fixture := newSavedClusterRun(t, "")
				fixture.setGPU(2)
				run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
				made, private := createSavedCluster(t, run)
				fixture.operation(stoppedStep, "running")
				fixture.platform.set(updatingState)
				run.config = withValues(t, run.config, map[string]tftypes.Value{
					nameNodePool: savedClusterPools(tc.workers, tc.gpu), nameStorageCeiling: storage,
				})
				prior, private := run.read(made, private)
				plan := run.plan(prior, private)
				lands(fixture, func() {
					fixture.setGPU(tc.theirs)
					fixture.operation(stoppedStep, "succeeded")
					fixture.setPool(tc.landed)
					if tc.theirs != 2 {
						fixture.operation("another", "succeeded")
					}
					fixture.platform.settle()
				})
				errs := diagnosticErrors(run.apply(t.Context(), prior, plan).diags)
				if stale := len(errs) == 1 && strings.Contains(errs[0], "changed since the plan"); stale != tc.wantStale || !stale && len(errs) != 0 {
					t.Errorf("got errors %v, want a stale plan %t", errs, tc.wantStale)
				}
				if sent := fixture.scalesSent(); (len(sent) == 2) != tc.wantScales || !tc.wantScales && len(sent) != 0 {
					t.Errorf("the apply sent scales %v, want both %t", sent, tc.wantScales)
				}
			})
		}
	}
}

// TestAPoolAtItsSizeLeavesTheScaleRequest checks that a pool already at its
// target after an earlier resize is omitted from the next request. The
// platform rejects a request that includes such a pool.
func TestAPoolAtItsSizeLeavesTheScaleRequest(t *testing.T) {
	for _, tc := range []struct {
		name, execution string
		landed, gpu     int
		want            []string
		stale           bool
	}{
		{name: "the stopped scale lands", execution: stoppedStep, landed: 3, gpu: 2, want: []string{"gpu=4"}},
		{name: "somebody takes it past", execution: "another", landed: 5, gpu: 2, stale: true},
		{name: "somebody takes the other past", execution: "another", landed: 3, gpu: 6, stale: true},
	} {
		for when, lands := range landings {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				run, fixture := newSavedClusterRun(t, "")
				fixture.setGPU(2)
				run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 2)})
				made, private := createSavedCluster(t, run)
				fixture.operation(stoppedStep, "running")
				fixture.platform.set(updatingState)
				run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(3, 4)})
				prior, private := run.read(made, private)
				plan := run.plan(prior, private)
				lands(fixture, func() {
					fixture.setGPU(tc.gpu)
					fixture.setPool(tc.landed)
					fixture.operation(tc.execution, "succeeded")
					fixture.platform.settle()
				})
				errs := diagnosticErrors(run.apply(t.Context(), prior, plan).diags)
				if stale := len(errs) == 1 && strings.Contains(strings.ToLower(errs[0]), "plan again"); stale != tc.stale || !stale && len(errs) != 0 {
					t.Errorf("got errors %v, want a request for a new plan %t", errs, tc.stale)
				}
				if sent := fixture.scalesSent(); !slices.Equal(sent, tc.want) {
					t.Errorf("the apply sent scales %v, want %v", sent, tc.want)
				}
			})
		}
	}
}

// TestOnlyThePlannedOperationShortensTheRequest checks that a pool drops out
// of the request only if the operation running at plan time
// brought it to the target.
func TestOnlyThePlannedOperationShortensTheRequest(t *testing.T) {
	var check scaleCheck
	check.request.NodePools = append(check.request.NodePools,
		k0rdent.ClusterNodePoolScaleRequest{Id: "workers", NodeCount: 3}, k0rdent.ClusterNodePoolScaleRequest{Id: "gpu", NodeCount: 4})
	u := &clusterUpdate{running: runningOperation{Execution: stoppedStep}}
	for execution, shortens := range map[string]bool{stoppedStep: true, "another": false} {
		live := decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "operation": map[string]any{"executionId": execution},
			"nodePools": []any{map[string]any{"id": "workers", "nodeCount": 3}, map[string]any{"id": "gpu", "nodeCount": 2}}})
		var left satisfiedScalePools
		if errors.As(u.skipSatisfiedScaleTargets(check, *live, nil), &left) != shortens || shortens && (len(left.remaining.NodePools) != 1 || left.remaining.NodePools[0].Id != "gpu") {
			t.Errorf("after operation %q the request keeps %v, want it shortened %t", execution, left.remaining.NodePools, shortens)
		}
	}
}

// TestTheSecondScaleStopsForSomebodyElses simulates another caller resizing
// the second pool between two scale requests.
func TestTheSecondScaleStopsForSomebodyElses(t *testing.T) {
	for name, theirs := range map[string]int{"part of the way": 3, "past it": 1, "the other way": 7} {
		t.Run(name, func(t *testing.T) {
			run, fixture := newSavedClusterRun(t, "")
			fixture.setGPU(4)
			run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, 4)})
			prior, private := createSavedCluster(t, run)
			run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(3, 2)})
			plan := run.plan(prior, private)
			fixture.afterScale = func() { fixture.setGPU(theirs) }
			errs := diagnosticErrors(run.apply(t.Context(), prior, plan).diags)
			if len(errs) != 1 || !strings.Contains(strings.ToLower(errs[0]), "plan again") {
				t.Errorf("want one error that asks for a new plan, got %v", errs)
			}
			if sent := fixture.scalesSent(); !slices.Equal(sent, []string{"workers=3"}) || fixture.gpu != theirs {
				t.Errorf("the apply sent scales %v and left gpu at %d, want only the growth and %d", sent, fixture.gpu, theirs)
			}
		})
	}
}

// A create that didn't finish leaves no count for a pool that `node_pool`
// left out. A plan that adds the pool then may grow it, and never shrinks it.
func TestAnUnrecordedPoolNeverShrinks(t *testing.T) {
	pools := func(sizes map[string]int64) types.Map {
		models := map[string]clusterNodePoolModel{}
		for id, size := range sizes {
			models[id] = clusterNodePoolModel{NodeCount: types.Int64Value(size), Labels: types.MapNull(types.StringType),
				Taints: types.ListNull(nodeTaintObjectType()), EffectiveTaints: types.ListNull(nodeTaintObjectType())}
		}
		value, diags := types.MapValueFrom(t.Context(), clusterNodePoolObjectType(), models)
		if diags.HasError() {
			t.Fatal(diags)
		}
		return value
	}
	for live, stale := range map[int]bool{1: false, 3: false, 5: true} {
		u := &clusterUpdate{unconfirmed: true, plan: clusterModel{NodePool: pools(map[string]int64{"gpu": 3})}, prior: clusterModel{NodePool: pools(nil)}}
		got := decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "nodePools": []any{map[string]any{"id": "gpu", "nodeCount": live}}})
		if err := u.checkPlannedPools(t.Context(), *got); (err != nil) != stale {
			t.Errorf("a pool with %d nodes planned at 3: %v, want a refusal %t", live, err, stale)
		}
	}
}

// Pool counts that can't be read prove nothing, so the write is refused.
func TestUnreadablePlannedPoolsAreRefused(t *testing.T) {
	broken := types.MapValueMust(types.StringType, map[string]attr.Value{"gpu": types.StringValue("three")})
	for _, u := range []*clusterUpdate{{plan: clusterModel{NodePool: broken}}, {prior: clusterModel{NodePool: broken}}} {
		if err := u.checkPlannedPools(t.Context(), cluster.Observation{}); err == nil || !strings.Contains(err.Error(), "Plan again") {
			t.Errorf("got %v, want a request for a new plan", err)
		}
	}
}

// A pool that moved before the apply is refused at admission, before any wait
// or write, and the error names the saved plan.
func TestAMovedPoolIsRefusedAtAdmission(t *testing.T) {
	s := planBeside(t, 2, map[string]tftypes.Value{nameNodePool: workersValue(4), nameDisplayName: str("renamed")})
	s.fixture.settleOn("another", 1, 7)
	errs := diagnosticErrors(s.run.apply(t.Context(), s.prior, s.plan).diags)
	if len(errs) != 1 || !strings.HasPrefix(errs[0], staleSavedClusterScale) || len(s.fixture.sent) != 0 {
		t.Errorf("sent %v with errors %v, want nothing sent and %q", s.fixture.sent, errs, staleSavedClusterScale)
	}
}

// A read that leaves a pool out says nothing about its count. Other checks
// decide whether a write may go out without it.
func TestAPoolTheReadLeavesOutHasNoCount(t *testing.T) {
	workers := func(size int64) types.Map {
		pools, diags := types.MapValueFrom(t.Context(), clusterNodePoolObjectType(), map[string]clusterNodePoolModel{"workers": {
			NodeCount: types.Int64Value(size), Labels: types.MapNull(types.StringType),
			Taints: types.ListNull(nodeTaintObjectType()), EffectiveTaints: types.ListNull(nodeTaintObjectType()),
		}})
		if diags.HasError() {
			t.Fatal(diags)
		}
		return pools
	}
	u := &clusterUpdate{prior: clusterModel{NodePool: workers(2)}, plan: clusterModel{NodePool: workers(3)}}
	if err := u.checkPlannedPools(t.Context(), cluster.Observation{}); err != nil {
		t.Errorf("a missing count was compared: %v", err)
	}
}

// TestAnUnchangedPoolAfterAStoppedCreate contrasts a normal update, which
// omits unchanged sizes, with an upgrade after an interrupted create. The
// upgrade sends all configured counts, so drift in any of those
// pools stops the apply.
func TestAnUnchangedPoolAfterAStoppedCreate(t *testing.T) {
	pools, diags := types.MapValueFrom(t.Context(), clusterNodePoolObjectType(), map[string]clusterNodePoolModel{"workers": {
		NodeCount: types.Int64Value(2), Labels: types.MapNull(types.StringType),
		Taints: types.ListNull(nodeTaintObjectType()), EffectiveTaints: types.ListNull(nodeTaintObjectType()),
	}})
	if diags.HasError() {
		t.Fatal(diags)
	}
	for _, unfinished := range []bool{true, false} {
		for live, moved := range map[int]bool{2: false, 1: true, 4: true} {
			u := &clusterUpdate{unconfirmed: unfinished, prior: clusterModel{NodePool: pools}, plan: clusterModel{NodePool: pools}}
			u.h.uid = identityHeld
			got := decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "nodePools": []any{map[string]any{"id": "workers", "nodeCount": live}}})
			if err := u.checkPlannedPools(t.Context(), *got); (err != nil) != (moved && unfinished) {
				t.Errorf("unfinished create %t, %d workers live: %v", unfinished, live, err)
			}
		}
	}
}

// TestAPoolJoinsOrLeavesWhileAStoppedScaleRuns checks changes to `node_pool`
// during a resize. The earlier operation may move a joining pool toward its
// target and leave a departing pool at any size. A change by another operation
// invalidates the plan.
func TestAPoolJoinsOrLeavesWhileAStoppedScaleRuns(t *testing.T) {
	for _, tc := range []struct {
		name            string
		managed         int // gpu nodes in `node_pool` before, if any.
		planned, landed int // gpu nodes in `node_pool` now, if any, and on the cluster in the end.
		execution       string
		want            []string
		stale           bool
	}{
		{"joins", 0, 5, 1, stoppedStep, []string{"gpu=5"}, false},
		{"joins, moved on the way", 0, 5, 3, stoppedStep, []string{"gpu=5"}, false},
		{"joins, moved past", 0, 5, 6, stoppedStep, nil, true},
		{"joins, moved by somebody else", 0, 5, 3, "another", nil, true},
		{"leaves", 1, 0, 1, stoppedStep, nil, false},
		{"leaves, moved", 1, 0, 3, stoppedStep, nil, false},
		{"leaves, moved by somebody else", 1, 0, 3, "another", nil, true},
	} {
		for when, lands := range landings {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				run, fixture := newSavedClusterRun(t, "1.4.0")
				fixture.setGPU(1)
				run.config = withValues(t, run.config, map[string]tftypes.Value{nameNodePool: savedClusterPools(2, tc.managed)})
				made, private := createSavedCluster(t, run)
				fixture.operation(stoppedStep, "running")
				fixture.platform.set(updatingState)
				run.config = withValues(t, run.config, map[string]tftypes.Value{
					nameNodePool: savedClusterPools(2, tc.planned), nameSecurityGroups: tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, []tftypes.Value{str("sg-ours")}),
					nameStorageCeiling: tftypes.NewValue(tftypes.Number, 200), // It goes out after the groups, which run an operation of their own.
				})
				prior, private := run.read(made, private)
				plan := run.plan(prior, private)
				lands(fixture, func() {
					fixture.setGPU(tc.landed)
					fixture.operation(tc.execution, "succeeded")
					fixture.platform.settle()
				})
				errs := diagnosticErrors(run.apply(t.Context(), prior, plan).diags)
				if stale := len(errs) == 1 && strings.Contains(errs[0], "changed since the plan"); stale != tc.stale || !stale && len(errs) != 0 {
					t.Errorf("got errors %v, want a stale plan %t", errs, tc.stale)
				}
				if sent := fixture.scalesSent(); !slices.Equal(sent, tc.want) {
					t.Errorf("the apply sent scales %v, want %v", sent, tc.want)
				}
			})
		}
	}
}

// The counts are recorded only while they can be trusted. A cluster that's
// being created may not list every pool yet.
func TestUnmanagedPoolCountsAreRecordedByState(t *testing.T) {
	live := decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "nodePools": []any{map[string]any{"id": "gpu", "nodeCount": 3}}})
	for state, recorded := range map[string]bool{settledState: true, updatingState: true, creatingState: false, failedState: false, stateDeleting: false} {
		private := memPrivate{}
		if diags := recordUnmanagedPoolCounts(t.Context(), private, clusterModel{State: types.StringValue(state)}, live); diags.HasError() {
			t.Fatal(diags)
		}
		if counts, _ := clusterUnmanagedPoolCountsKey.get(t.Context(), private); (counts["gpu"] == 3) != recorded {
			t.Errorf("a cluster in %q recorded %v, want them recorded %t", state, counts, recorded)
		}
	}
}
