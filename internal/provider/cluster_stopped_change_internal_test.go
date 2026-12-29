package provider

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const stoppedStep = "stopped-step"

// stoppedApply models a cluster on version 1 with two workers. The next plan
// runs while the platform is still processing a request from
// the interrupted apply.
type stoppedApply struct {
	run     *protocolRun
	fixture *savedClusterFixture
	prior   tftypes.Value
	plan    protoPlan
}

func planOverRunning(t *testing.T, apiVersion string, target, workers int) stoppedApply {
	t.Helper()
	return planOverRunningScale(t, apiVersion, 2, target, workers)
}

func planOverRunningScale(t *testing.T, apiVersion string, from, target, workers int) stoppedApply {
	t.Helper()
	run, fixture := newSavedClusterRun(t, apiVersion)
	fixture.versions = (&upgradeAPI{}).handler(t)
	fixture.platform.setField("clusterType", verRef(1))
	run.config = withValues(t, run.config, map[string]tftypes.Value{nameClusterType: str(verRef(1))})
	made, private := createSavedCluster(t, run)
	fixture.setPool(from)
	fixture.operation(stoppedStep, "running")
	fixture.platform.set(updatingState)
	run.config = withValues(t, run.config, map[string]tftypes.Value{
		nameClusterType: str(verRef(target)), nameNodePool: workersValue(workers),
	})
	prior, private := run.read(made, private)
	return stoppedApply{run, fixture, prior, run.plan(prior, private)}
}

func (f *savedClusterFixture) operation(execution, status string) {
	f.platform.setField("operation", map[string]any{"executionId": execution, "status": status})
}

// settleOn finishes the running operation and sets the cluster version and
// size to the values left by the specified execution.
func (f *savedClusterFixture) settleOn(execution string, version, workers int) {
	f.operation(execution, "succeeded")
	f.platform.setField("clusterType", verRef(version))
	f.setPool(workers)
	f.platform.settle()
}

func (s stoppedApply) finishes(t *testing.T, version, upgrades, workers int) {
	t.Helper()
	got := s.run.apply(t.Context(), s.prior, s.plan)
	if errs := diagnosticErrors(got.diags); len(errs) != 0 {
		t.Fatalf("the apply after a stopped one failed: %v", errs)
	}
	conforms(t, s.plan.state, got.state)
	if bound := recoveryValue(t, got.state, "cluster_type_resolved"); !bound.Equal(str(verRef(version))) {
		t.Errorf("the apply recorded %s, want version %d", bound, version)
	}
	if s.fixture.upgrades != upgrades || s.fixture.workers != workers {
		t.Errorf("the apply sent %d upgrades and left %d workers, want %d and %d", s.fixture.upgrades, s.fixture.workers, upgrades, workers)
	}
	var private map[string][]byte
	if err := json.Unmarshal(got.private, &private); err != nil {
		t.Fatal(err)
	}
	if len(private[clusterRunningKey.name]) != 0 {
		t.Error("the settled cluster still has a running operation on record")
	}
}

// refuses checks for a single error containing one of the expected messages
// and verifies that apply sent no upgrade, scale, or patch requests.
func (s stoppedApply) refuses(t *testing.T, says ...string) {
	t.Helper()
	got := s.run.apply(t.Context(), s.prior, s.plan)
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !slices.ContainsFunc(says, func(text string) bool { return strings.Contains(errs[0], text) }) {
		t.Errorf("want one error saying one of %q, got %v", says, errs)
	}
	if s.fixture.upgrades != 0 || s.fixture.scales != 0 || s.fixture.patches != 0 {
		t.Errorf("a refused apply sent %d upgrades, %d scales and %d patches", s.fixture.upgrades, s.fixture.scales, s.fixture.patches)
	}
}

func TestStoppedUpgradeFinishesWithTheNextApply(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		target, workers, upgrades int
	}{
		{"two versions", 4, 2, 1},
		{"three versions", 5, 2, 2},
		{"three versions and a scale", 5, 3, 2},
	} {
		for _, api := range []string{"", "1.4.0"} {
			t.Run(tc.name+"/landed after the plan/api "+api, func(t *testing.T) {
				s := planOverRunning(t, api, tc.target, tc.workers)
				s.fixture.settleOn(stoppedStep, 2, 2)
				s.finishes(t, tc.target, tc.upgrades, tc.workers)
			})
			t.Run(tc.name+"/lands during the apply/api "+api, func(t *testing.T) {
				s := planOverRunning(t, api, tc.target, tc.workers)
				s.fixture.platform.interrupt = func() { s.fixture.settleOn(stoppedStep, 2, 2) }
				s.finishes(t, tc.target, tc.upgrades, tc.workers)
			})
		}
	}
}

func TestStoppedUpgradeStopsForSomebodyElsesChange(t *testing.T) {
	const stale = "Cluster binding changed since the plan"
	for _, tc := range []struct {
		name   string
		target int
		says   string
		change func(*savedClusterFixture)
	}{
		{"another step on the way", 5, stale, func(f *savedClusterFixture) { f.settleOn("another", 4, 2) }},
		{"the same version, by another operation", 4, stale, func(f *savedClusterFixture) { f.settleOn("another", 2, 2) }},
		{"a version past the configured one", 4, stale, func(f *savedClusterFixture) { f.settleOn(stoppedStep, 5, 2) }},
		{"a scale after the step", 4, stale, func(f *savedClusterFixture) { f.settleOn("another", 2, 3) }},
		{"a group change after the step", 4, stale, func(f *savedClusterFixture) {
			f.settleOn("another", 2, 2)
			f.platform.setField("securityGroups", []any{"sg-theirs"})
		}},
		{"an operation with no ID", 4, stale, func(f *savedClusterFixture) {
			f.settleOn("", 2, 2)
			f.platform.setField("operation", nil)
		}},
		{"a new cluster under the ID", 4, "UID", func(f *savedClusterFixture) {
			f.settleOn(stoppedStep, 2, 2)
			f.platform.setField("uid", "99999999-0000-4000-8000-000000000009")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := planOverRunning(t, "", tc.target, 2)
			tc.change(s.fixture)
			s.refuses(t, tc.says)
		})
		t.Run(tc.name+", during the apply", func(t *testing.T) {
			s := planOverRunning(t, "", tc.target, 2)
			s.fixture.platform.interrupt = func() { tc.change(s.fixture) }
			s.refuses(t, tc.says, "Upgrades are forward-only", `node pool "workers" changed since the plan`)
		})
	}
}

// TestVersionBetweenThePlannedAndTheConfigured checks that an intermediate
// version is newer than the version observed at plan time and older than the
// configured target.
func TestVersionBetweenThePlannedAndTheConfigured(t *testing.T) {
	r := withMeta(&clusterResource{}, testClusterMeta(t, (&upgradeAPI{}).serve(t).URL, time.Minute))
	for _, tc := range []struct {
		from, at, to string
		want         bool
	}{
		{verRef(1), verRef(2), verRef(5), true},
		{verRef(2), verRef(1), verRef(5), false},
		{verRef(1), verRef(1), verRef(5), false},
		{verRef(1), verRef(5), verRef(5), false},
		{verRef(1), verRef(5), verRef(4), false},
		{verRef(1), strings.Replace(verRef(2), "/gpu/", "/other/", 1), verRef(5), false},
		{verRef(1), "", verRef(5), false},
	} {
		if got := r.versionBetween(t.Context(), "r", tc.from, tc.at, tc.to); got != tc.want {
			t.Errorf("%s between %s and %s: %t, want %t", tc.at, tc.from, tc.to, got, tc.want)
		}
	}
}

// TestStoppedUpgradeGoesOnAfterItsOwnScale checks that starting a new
// execution to scale the cluster doesn't invalidate the version reached by the
// interrupted upgrade.
func TestStoppedUpgradeGoesOnAfterItsOwnScale(t *testing.T) {
	s := planOverRunning(t, "", 5, 3)
	s.fixture.scaleExecution = "own-scale"
	s.fixture.settleOn(stoppedStep, 2, 2)
	s.finishes(t, 5, 2, 3)
}

// Once this apply's own step reached a version, an earlier one is stale, even
// the one a stopped step reached.
func TestVersionBaseFollowsTheReachedStep(t *testing.T) {
	base := clusterVersionBase{prior: verRef(1), target: verRef(5),
		landed: func(context.Context, clusterVersionBase, cluster.Observation) bool { return true }}
	live := *decodeAs[cluster.Observation](t, map[string]any{"id": "c1", "clusterType": verRef(2)})
	if err := base.check(t.Context(), live); err != nil {
		t.Errorf("the landed version was refused: %v", err)
	}
	base.reached = verRef(4)
	if base.check(t.Context(), live) == nil {
		t.Error("version 2 was accepted after this apply reached version 4")
	}
}

// A row can say `updating` while the operation on record belongs to another
// read of the cluster. Then nothing says what ran when the plan was made.
func TestPlannedOperationBelongsToThePlansRead(t *testing.T) {
	private := memPrivate{}
	diags := recordRunningOperation(t.Context(), private, *decodeAs[cluster.Observation](t, map[string]any{
		"id": "c1", "state": updatingState, "clusterType": verRef(1), "operation": map[string]any{"executionId": stoppedStep},
	}))
	if diags.HasError() {
		t.Fatal(diags)
	}
	for _, tc := range []struct {
		state   string
		version int
		want    string
	}{{updatingState, 1, stoppedStep}, {settledState, 1, ""}, {updatingState, 2, ""}} {
		prior := clusterModel{State: types.StringValue(tc.state), ClusterTypeResolved: types.StringValue(verRef(tc.version))}
		if got := plannedOperation(t.Context(), private, prior).Execution; got != tc.want {
			t.Errorf("a row %s on version %d has operation %q, want %q", tc.state, tc.version, got, tc.want)
		}
	}
}

// TestStoppedUpgradeStopsForAnotherStepBetweenItsWrites simulates another
// caller upgrading the cluster between writes. Even if the version advances
// toward the target, the new execution must stop the apply.
func TestStoppedUpgradeStopsForAnotherStepBetweenItsWrites(t *testing.T) {
	s := planOverRunning(t, "", 5, 2)
	s.run.config = withValues(t, s.run.config, map[string]tftypes.Value{nameDisplayName: str("renamed")})
	s.plan = s.run.plan(s.prior, s.plan.private)
	s.fixture.settleOn(stoppedStep, 2, 2)
	s.fixture.afterPatch = func() { s.fixture.settleOn("another", 4, 2) }
	errs := diagnosticErrors(s.run.apply(t.Context(), s.prior, s.plan).diags)
	if len(errs) != 1 || !strings.Contains(errs[0], "Cluster binding changed since the plan") {
		t.Errorf("want one error about the binding, got %v", errs)
	}
	if s.fixture.patches != 1 || s.fixture.upgrades != 0 {
		t.Errorf("the apply sent %d patches and %d upgrades, want the rename alone", s.fixture.patches, s.fixture.upgrades)
	}
}

// A plan made over a settled cluster stays bound to the version it read, even
// if the last operation is still the same one.
func TestSettledPlanRefusesALaterVersion(t *testing.T) {
	s := planOverRunning(t, "", 4, 2)
	s.fixture.settleOn(stoppedStep, 1, 2)
	s.prior, s.plan.private = s.run.read(s.prior, s.plan.private)
	s.plan = s.run.plan(s.prior, s.plan.private)
	s.fixture.settleOn(stoppedStep, 2, 2)
	s.refuses(t, "Cluster binding changed since the plan")
}

func TestStoppedScaleThenAnotherSize(t *testing.T) {
	const stale = `node pool "workers" changed since the plan`
	for _, tc := range []struct {
		name             string
		from             int
		version, workers int
		execution        string
		live             int
		says             string
	}{
		{"part of the way up", 2, 1, 5, stoppedStep, 3, ""},
		{"all the way", 2, 1, 3, stoppedStep, 3, ""},
		{"part of the way, beside an upgrade", 2, 4, 4, stoppedStep, 3, ""},
		{"all the way, beside an upgrade", 2, 4, 3, stoppedStep, 3, ""},
		{"somebody else's scale", 2, 1, 5, "another", 3, stale},
		{"somebody else's scale, beside an upgrade", 2, 4, 4, "another", 3, stale},
		{"past the new size", 2, 1, 3, stoppedStep, 5, stale},
		{"past the new size, beside an upgrade", 2, 4, 3, stoppedStep, 5, stale},
		{"part of the way down", 6, 1, 3, stoppedStep, 4, ""},
		{"part of the way down, beside an upgrade", 6, 4, 3, stoppedStep, 4, ""},
		{"past the new size going down", 6, 1, 4, stoppedStep, 3, stale},
		{"past the new size going down, beside an upgrade", 6, 4, 4, stoppedStep, 3, stale},
		{"the other way", 2, 1, 3, stoppedStep, 1, stale},
	} {
		for when, land := range map[string]func(stoppedApply, func()){
			"before the apply": func(_ stoppedApply, settle func()) { settle() },
			"during the apply": func(s stoppedApply, settle func()) { s.fixture.platform.interrupt = settle },
		} {
			t.Run(tc.name+"/"+when, func(t *testing.T) {
				s := planOverRunningScale(t, "", tc.from, tc.version, tc.workers)
				land(s, func() { s.fixture.settleOn(tc.execution, 1, tc.live) })
				if tc.says != "" {
					s.refuses(t, tc.says, "changed direction at")
					return
				}
				upgrades := 0
				if tc.version != 1 {
					upgrades = 2
				}
				s.finishes(t, tc.version, upgrades, tc.workers)
			})
		}
	}
}
