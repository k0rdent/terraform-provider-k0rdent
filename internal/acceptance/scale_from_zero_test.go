package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

// A cluster created with an empty pool grows that pool, and shrinks it back
// to empty, each in place through a saved plan, as a pipeline adds GPU
// capacity to a cluster that started CPU-only. The companion pool stays at
// its minimum beside it when the cluster type supplies one.
func TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero(t *testing.T) {
	t.Parallel()
	fixture := emptyPoolFixture(t)
	c, grow, path, name := fixture.cli, fixture.grow, fixture.path, fixture.name
	write := fixture.write

	want := write(0)
	appliesSaved(t, c, "create", []string{"create"})
	uid := assertCreateOutcome(t, c, name, "active", false)
	platformPoolsAre(t, path, want)

	steps := []int{1, 0}
	if noReservations() {
		t.Log(noReservationsScaleDown)
		steps = steps[:1]
	}
	for _, n := range steps {
		want = write(n)
		plan := appliesSaved(t, c, fmt.Sprintf("scale %s to %d", grow, n), []string{"update"})
		requireNoEmptyPoolWarning(t, plan)
		assertClusterInstance(t, c, uid, "active", false)
		platformPoolsAre(t, path, want)
		if n == 1 {
			t.Logf("scaled the empty pool %s from zero to one", grow)
		}
	}

	destroyEmptyPoolFixture(t, fixture)
}

func requireNoEmptyPoolWarning(t *testing.T, plan string) {
	t.Helper()
	if strings.Contains(plan, "Cannot scale a cluster pool up from zero") || strings.Contains(plan, "Apply checks the live pool count") {
		t.Fatalf("the saved plan warned about growth from zero:\n%s", plan)
	}
}

func destroyEmptyPoolFixture(t *testing.T, f emptyPoolCase) {
	t.Helper()
	appliesSaved(t, f.cli, "destroy", []string{"delete"}, "-destroy")
	requireNoManagedState(t, f.cli)
	awaitFakeGone(t, f.path)
}

type emptyPoolCase struct {
	cli                            *cliRun
	name, path, typ, grow, display string
	others                         map[string]int
}

func emptyPoolFixture(t *testing.T) emptyPoolCase {
	t.Helper()
	return emptyPoolFixtureFor(t, realOr("ACC_REAL_PIPELINE_SCALE_CLUSTER_ID", "acc-scale-from-zero"))
}

func emptyPoolFixtureFor(t *testing.T, name string) emptyPoolCase {
	t.Helper()
	f := emptyPoolCase{cli: newCLIRun(t), name: name, path: clusterAPIPath(name),
		typ: "mixed-cpu-gpu", grow: "gpu-workers", display: "acceptance", others: map[string]int{"cpu-workers": 1}}
	if realAPI {
		f.typ, f.grow, f.others = accClusterType, accWorkerPool, map[string]int{}
		if base := realOr("ACC_REAL_PIPELINE_SCALE_BASE_POOL", ""); base != "" {
			if base == f.grow {
				t.Fatal("the companion worker pool must differ from the pool that scales")
			}
			f.others[base] = 1
		}
	}
	recordSweepName(t, "cluster", name)
	recorder := newPipelineRecorder(t, endpoint)
	f.cli.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	noted := recordEmptyPoolCreate(recorder, realapi.SweepObject{Kind: "cluster", ID: name, Region: accRegion, Project: accProject})
	t.Cleanup(func() {
		if err := cleanupEmptyPoolCluster(t, name, noted.Load()); err != nil {
			t.Error(err)
		}
	})
	return f
}

func recordEmptyPoolCreate(recorder *pipelineRecorder, cluster realapi.SweepObject) *atomic.Pointer[realapi.SweepObject] {
	var noted atomic.Pointer[realapi.SweepObject]
	recorder.setResponseEdit(func(resp *http.Response) error {
		made, err := realapi.CreatedObject(resp)
		want := cluster
		want.UID = made.UID
		if err == nil && made == want && realapi.ValidSweepUID(made.UID) {
			made.UID = strings.ToLower(made.UID)
			noted.Store(&made)
		}
		return nil
	})
	return &noted
}

func cleanupEmptyPoolCluster(t *testing.T, name string, made *realapi.SweepObject) error {
	t.Helper()
	if made == nil {
		t.Logf("cleanup of %s skipped because its create response recorded no UID. The sweep reports what's left", name)
		return nil
	}
	ctx := context.WithoutCancel(t.Context())
	meta, err := sweepMeta(ctx)
	if err != nil {
		return fmt.Errorf("configure cleanup of %s: %w", name, err)
	}
	run := &sweepRun{
		meta: meta, region: made.Region,
		names: map[string]bool{"cluster\t" + name: true},
		made:  map[realapi.SweepObject]bool{*made: true},
	}
	err = run.sweepOne(ctx, *made)
	if errors.Is(err, errNotOurs) {
		t.Logf("cleanup of %s: %v. The sweep reports what's left", name, err)
		return nil
	}
	return err
}

func (f emptyPoolCase) write(n int) map[string]int {
	pools := maps.Clone(f.others)
	pools[f.grow] = n
	var lines strings.Builder
	for _, id := range slices.Sorted(maps.Keys(pools)) {
		fmt.Fprintf(&lines, "    %q = { node_count = %d }\n", id, pools[id])
	}
	f.cli.write(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "/v1/regions/%s/compute/cluster-types/%s"
  display_name = %q
  node_pool = {
%s  }
}
`, clusterType, f.name, accRegion, f.typ, f.display, lines.String()))
	return pools
}

// noReservationsScaleDown is why the empty-pool test stops after the scale up
// on a landscape whose gaps name no-hosts.
const noReservationsScaleDown = "landscape gap no-hosts: the scale back to zero is left out, since the platform refuses a scale of a pool with nodes and no bound infrastructure reservation, which only a landscape with hosts binds"

// appliesSaved plans into a file, fails unless the cluster's planned actions
// are want, applies that file, and unless it destroyed, requires an empty
// follow-up plan. It returns the saved plan's output.
func appliesSaved(t *testing.T, c *cliRun, step string, want []string, planArgs ...string) string {
	t.Helper()
	file := strings.ReplaceAll(step, " ", "-") + ".tfplan"
	output := c.must(append([]string{"plan", "-out=" + file}, planArgs...)...)
	var got []string
	for _, ch := range plannedChanges(t, c.must("show", "-json", file)) {
		if ch.address == clusterType+".test" {
			got = ch.actions
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("%s: the saved plan has the cluster %v, want %v", step, got, want)
	}
	c.must("apply", file)
	if slices.Contains(planArgs, "-destroy") {
		return output
	}
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("%s: the plan after it exited %d, want an empty plan:\n%s", step, code, out)
	}
	return output
}

// platformPoolsAre fails unless the platform's cluster at path has exactly
// the configured pools' counts, ignoring a control-plane pool the
// configuration doesn't name.
func platformPoolsAre(t *testing.T, path string, want map[string]int) {
	t.Helper()
	status, body, err := readFake(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: %d %v", path, status, err)
	}
	got, err := poolCounts(body)
	if err != nil {
		t.Fatal(err)
	}
	for id := range got {
		if _, named := want[id]; !named && id == "control-plane" {
			delete(got, id)
		}
	}
	if !maps.Equal(got, want) {
		t.Fatalf("the platform's pools are %v, want %v", got, want)
	}
}

// poolCounts is each pool's node count in a cluster's read, by the cluster
// type's pool id.
func poolCounts(body []byte) (map[string]int, error) {
	var c struct {
		NodePools []struct {
			ID        string `json:"id"`
			TypePool  string `json:"clusterTypeNodePoolId"`
			NodeCount int    `json:"nodeCount"`
		} `json:"nodePools"`
	}
	if err := json.Unmarshal(body, &c); err != nil {
		return nil, fmt.Errorf("reading the cluster's pools: %w: %s", err, body)
	}
	got := map[string]int{}
	for _, p := range c.NodePools {
		id := p.TypePool
		if id == "" {
			id = p.ID
		}
		got[id] = p.NodeCount
	}
	return got, nil
}
