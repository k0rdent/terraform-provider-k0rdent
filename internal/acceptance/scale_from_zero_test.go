package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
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
	if !realAPI {
		c.addEnv("K0RDENT_API_VERSION", "v1.3.2-rc.2")
	}

	want := write(0)
	appliesSaved(t, c, "create", []string{"create"})
	uid := assertCreateOutcome(t, c, name, "active", false)
	platformPoolsAre(t, path, want)

	if realAPI && provider.EmptyPoolScaleAffected(os.Getenv("K0RDENT_API_VERSION")) {
		assertReservedEmptyPoolGuard(t, fixture, uid, want)
		destroyEmptyPoolFixture(t, fixture)
		return
	}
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

func assertReservedEmptyPoolGuard(t *testing.T, f emptyPoolCase, uid string, want map[string]int) {
	t.Helper()
	f.display = "change while growing"
	f.write(2)
	trace := assertEmptyPoolRefusal(t, f.cli, f.path, f.grow)
	assertClusterInstance(t, f.cli, uid, "active", false)
	platformPoolsAre(t, f.path, want)
	t.Logf(testmatrix.EmptyPoolGuardOnly+"%s warned and refused before any cluster write", f.grow)
	if os.Getenv("ACC_REAL_PIPELINE_SCALE_PROBE") == "1" && !noReservations() {
		probeEmptyPoolOnKind(t, f, trace)
	}
}

func probeEmptyPoolOnKind(t *testing.T, f emptyPoolCase, trace string) {
	t.Helper()
	gateway, err := url.Parse(os.Getenv("K0RDENT_ENDPOINT"))
	kube := os.Getenv("REAL_API_KUBE_CONTEXT")
	if err != nil || gateway.Scheme != "http" || gateway.Hostname() != "localhost" || gateway.User != nil || !strings.HasPrefix(kube, "kind-") {
		t.Fatal("the platform scale probe requires a disposable kind stack on localhost")
	}
	// Only this disposable kind probe deliberately exercises the underlying scale failure.
	f.cli.addEnv("K0RDENT_API_VERSION", "v1.4.0-dev.10")
	f.display = "acceptance"
	f.write(2)
	const saved = "probe-empty-pool.tfplan"
	f.cli.must("plan", "-out="+saved)
	out, code := f.cli.runCode("apply", saved)
	if code != 1 || !strings.Contains(out, "reason INTERNAL") || !strings.Contains(out, "The cluster did not settle after scaling") {
		t.Fatalf("the platform probe exited %d, want the item 22 INTERNAL scale failure:\n%s", code, out)
	}
	if writes := tracedClusterWrites(t, trace, f.path); !slices.Contains(writes, "POST scale") {
		t.Fatalf("the platform probe did not send a scale write: %v", writes)
	}
	execution := requireMissingPoolExecution(t, f, kube)
	t.Logf("expected platform failure waiting on item 22: scale execution %s for %s reported the missing rendered pool", execution, f.grow)
}

func requireMissingPoolExecution(t *testing.T, f emptyPoolCase, kube string) string {
	t.Helper()
	status, raw, err := readFake(f.path)
	var cluster struct {
		Operation struct {
			ExecutionID string `json:"executionId"`
		} `json:"operation"`
	}
	if err != nil || status != http.StatusOK || json.Unmarshal(raw, &cluster) != nil || cluster.Operation.ExecutionID == "" {
		t.Fatalf("could not identify the failed scale execution (HTTP %d)", status)
	}
	execution := cluster.Operation.ExecutionID
	names, err := exec.CommandContext(t.Context(), "kubectl", "--context", kube, "get", "deployments", "--all-namespaces",
		"--field-selector=metadata.name=workflow-worker", "-o", `jsonpath={.items[*].metadata.namespace}`).Output()
	namespaces := strings.Fields(string(names))
	if err != nil || len(namespaces) != 1 {
		t.Fatalf("expected one workflow worker in the disposable kind stack: %v", err)
	}
	logs, err := exec.CommandContext(t.Context(), "kubectl", "--context", kube, "-n", namespaces[0],
		"logs", "deployment/workflow-worker", "--since=10m").Output()
	if err != nil {
		t.Fatalf("could not read the disposable kind workflow worker's logs: %v", err)
	}
	want := fmt.Sprintf("workers.pools has no pool named %q", f.grow)
	for line := range strings.SplitSeq(string(logs), "\n") {
		var event struct {
			ExecutionID string `json:"executionId"`
			Error       string `json:"error"`
		}
		if json.Unmarshal([]byte(line), &event) == nil && event.ExecutionID == execution && event.Error == want {
			return execution
		}
	}
	t.Fatalf("workflow execution %s did not report the missing rendered pool %q", execution, f.grow)
	return ""
}

func tracedClusterWrites(t *testing.T, trace, clusterPath string) []string {
	t.Helper()
	log, err := os.ReadFile(trace)
	if err != nil {
		t.Fatalf("read the Terraform provider request trace: %v", err)
	}
	var writes []string
	collection := path.Dir(clusterPath)
	seen := false
	for _, line := range strings.Split(string(log), "\n") {
		if !strings.Contains(line, "platform request:") || !strings.Contains(line, collection) {
			continue
		}
		seen = seen || strings.Contains(line, clusterPath) && strings.Contains(line, "method=GET")
		for _, method := range []string{"POST", "PATCH", "PUT", "DELETE"} {
			if strings.Contains(line, "method="+method) {
				name := method
				if strings.Contains(line, clusterPath+"/scale") {
					name += " scale"
				}
				writes = append(writes, name)
			}
		}
	}
	if !seen {
		t.Fatal("the provider request trace contains no reads of the cluster under test")
	}
	return writes
}

func assertEmptyPoolRefusal(t *testing.T, c *cliRun, path, pool string, advice ...string) string {
	t.Helper()
	dir := t.TempDir()
	c.addEnv("TF_LOG_PROVIDER", "TRACE")
	trace := func(step string) string {
		name := filepath.Join(dir, step+".log")
		c.addEnv("TF_LOG_PATH", name)
		return name
	}
	noWrites := func(log string) {
		t.Helper()
		if writes := tracedClusterWrites(t, log, path); len(writes) != 0 {
			t.Fatalf("%s includes cluster writes: %v", filepath.Base(log), writes)
		}
	}
	planLog := trace("plan")
	const plan = "grow-empty-pool.tfplan"
	out, code := c.runCode("plan", "-detailed-exitcode", "-out="+plan)
	if code != 2 || !strings.Contains(out, "Warning: Cannot scale a cluster pool up from zero") {
		t.Fatalf("the plan must warn and allow a saved update, got exit %d:\n%s", code, out)
	}
	mustSay(t, "the plan", out, pool, "replace the whole cluster", "positive node count at create", "This destroys the cluster and its workloads", "Apply checks the live count", "If the platform reports zero or omits the pool, apply stops before changing the cluster")
	mustSay(t, "the plan", out, advice...)
	noWrites(planLog)
	applyLog := trace("apply")
	out, code = c.runCode("apply", plan)
	if code != 1 {
		t.Fatalf("the saved apply must refuse, got exit %d:\n%s", code, out)
	}
	mustSay(t, "the apply", out, "Error: Cannot scale a cluster pool up from zero", pool,
		"replace the whole cluster", "positive node count at create", "This destroys the cluster and its workloads", "Apply refused before changing the cluster")
	mustSay(t, "the apply", out, advice...)
	noWrites(applyLog)
	return applyLog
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
