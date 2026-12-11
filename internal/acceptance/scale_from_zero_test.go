package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// A cluster created with an empty pool grows that pool, and shrinks it back
// to empty, each in place through a saved plan, as a pipeline adds GPU
// capacity to a cluster that started CPU-only. On the fake the CPU pool stays
// at its minimum beside it. A real API's type names one worker pool, which
// starts empty.
func TestAccAnEmptyPoolScalesUpAndBackToZero(t *testing.T) {
	t.Parallel()
	const name = "acc-scale-from-zero"
	path := clusterAPIPath(name)
	typ, grow, others := "mixed-cpu-gpu", "gpu-workers", map[string]int{"cpu-workers": 1}
	if realAPI {
		typ, grow, others = accClusterType, accWorkerPool, nil
	}
	c := newCLIRun(t)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	write := func(n int) map[string]int {
		pools := maps.Clone(others)
		if pools == nil {
			pools = map[string]int{}
		}
		pools[grow] = n
		var lines strings.Builder
		for _, id := range slices.Sorted(maps.Keys(pools)) {
			fmt.Fprintf(&lines, "    %q = { node_count = %d }\n", id, pools[id])
		}
		c.write(fmt.Sprintf(`
resource %q "test" {
  id           = %q
  cluster_type = "/v1/regions/%s/compute/cluster-types/%s"
  display_name = "acceptance"
  node_pool = {
%s  }
}
`, clusterType, name, accRegion, typ, lines.String()))
		return pools
	}

	want := write(0)
	appliesSaved(t, c, "create", []string{"create"})
	uid := assertCreateOutcome(t, c, name, "active", false)
	platformPoolsAre(t, path, want)

	steps := []int{2, 0}
	if noReservations() {
		t.Log(noReservationsScaleDown)
		steps = steps[:1]
	}
	for _, n := range steps {
		want = write(n)
		appliesSaved(t, c, fmt.Sprintf("scale %s to %d", grow, n), []string{"update"})
		assertClusterInstance(t, c, uid, "active", false)
		platformPoolsAre(t, path, want)
	}

	appliesSaved(t, c, "destroy", []string{"delete"}, "-destroy")
	requireNoManagedState(t, c)
	awaitFakeGone(t, path)
}

// noReservationsScaleDown is why the empty-pool test stops after the scale up
// on a landscape whose gaps name no-hosts.
const noReservationsScaleDown = "landscape gap no-hosts: the scale back to zero is left out, since the platform refuses a scale of a pool with nodes and no bound infrastructure reservation, which only a landscape with hosts binds"

// appliesSaved plans into a file, fails unless the cluster's planned actions
// are want, applies that file, and then, unless it destroyed, fails unless
// the next plan is empty.
func appliesSaved(t *testing.T, c *cliRun, step string, want []string, planArgs ...string) {
	t.Helper()
	file := strings.ReplaceAll(step, " ", "-") + ".tfplan"
	c.must(append([]string{"plan", "-out=" + file}, planArgs...)...)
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
		return
	}
	if out, code := c.runCode("plan", "-detailed-exitcode"); code != 0 {
		t.Fatalf("%s: the plan after it exited %d, want an empty plan:\n%s", step, code, out)
	}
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
