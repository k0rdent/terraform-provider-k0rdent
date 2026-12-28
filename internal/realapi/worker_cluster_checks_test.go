package realapi

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestWorkerClusterCheckNeedsItsInputs(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	c := &workerCluster{passed: map[string]bool{}, walkthroughRun: walkthroughRun{
		runner: &tfRun{o: newOutput(&out, &out), dir: filepath.Join(dir, "real"), results: filepath.Join(dir, "results.txt")}}}
	if err := privateDir(c.runner.dir); err != nil {
		t.Fatal(err)
	}
	ran := map[string]bool{}
	check := func(name string, needs []string, err error) {
		c.verify(t.Context(), name, needs, func() (string, error) { ran[name] = true; return "ok", err })
	}
	check("first", nil, errors.New("broken"))
	check("needs-first", []string{"first"}, nil)
	check("needs-the-skipped-one", []string{"needs-first"}, nil)
	check("independent", nil, nil)
	if !ran["independent"] || ran["needs-first"] || ran["needs-the-skipped-one"] {
		t.Fatalf("ran %v, want the independent check and none that needs the failed one", ran)
	}
	results := readText(filepath.Join(dir, "results.txt"))
	for _, want := range []string{"FAIL  real/first", "FAIL  real/needs-first", "needs first, which didn't pass", "FAIL  real/needs-the-skipped-one", "PASS  real/independent"} {
		if !strings.Contains(results, want) {
			t.Errorf("results lack %q:\n%s", want, results)
		}
	}
	c.record(t.Context(), "interrupted", nil, func() error { return errStopped })
	check("after-the-stop", nil, nil)
	if ran["after-the-stop"] {
		t.Error("a check ran after the run was stopped")
	}
}

func TestBoundClaimNeedsVolumeAndClass(t *testing.T) {
	claim := func(volume, class any) *tfjson.StateResource {
		return &tfjson.StateResource{AttributeValues: map[string]any{"spec": []any{map[string]any{"volume_name": volume, "storage_class_name": class}}}}
	}
	for name, tc := range map[string]struct {
		claim *tfjson.StateResource
		ok    bool
	}{
		"bound":     {claim("pv-1", "standard"), true},
		"no volume": {claim("", "standard"), false},
		"no class":  {claim("pv-1", nil), false},
		"no spec":   {&tfjson.StateResource{AttributeValues: map[string]any{"spec": []any{}}}, false},
		"missing":   {nil, false},
	} {
		if _, err := boundClaim(tc.claim); (err == nil) != tc.ok {
			t.Errorf("%s: error %v, want pass %t", name, err, tc.ok)
		}
	}
}

func TestClaimGoesBeforeTheCluster(t *testing.T) {
	const pod, claim, cluster = podAddress + ": Destruction complete after 1s\n", claimAddress + ": Destruction complete after 1s\n",
		"k0rdent_kubernetes_cluster.this[0]: Destroying... [id=c]\n"
	for _, tc := range []struct {
		log string
		ok  bool
	}{{pod + claim + cluster, true}, {claim + pod + cluster, true}, {pod + cluster + claim, false}, {cluster + pod + claim, false}, {claim + cluster, false}, {pod + claim, false}} {
		if _, err := claimWentFirst(tc.log); (err == nil) != tc.ok {
			t.Errorf("error %v, want pass %t for:\n%s", err, tc.ok, tc.log)
		}
	}
}

// TestStorageClaimConfigFollowsTheExample checks that the full example's
// cluster gets all the claim resources and that keeping only the connection
// removes those resources.
func TestStorageClaimConfigFollowsTheExample(t *testing.T) {
	example, err := readTreeFile(filepath.Join("../..", storageExample), "main.tf")
	if err != nil {
		t.Fatal(err)
	}
	full, override, err := storageClaimConfig(example, false)
	if err != nil {
		t.Fatal(err)
	}
	connection, _, err := storageClaimConfig(example, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`check "claim_bound"`, `check "pod_running"`, "wait_until_bound = true", "claim_name = ",
		`resource "kubernetes_persistent_volume_claim_v1" "probe"`, `resource "kubernetes_pod_v1" "probe"`} {
		if !strings.Contains(full, want) {
			t.Errorf("the claim's configuration lacks %s", want)
		}
		if strings.Contains(connection, want) {
			t.Errorf("the connection alone still has %s", want)
		}
	}
	if !strings.Contains(full, workerSleep) || strings.Contains(full, exampleSleep) {
		t.Error("the pod still ends after the example's hour")
	}
	for _, config := range []string{full, connection} {
		if strings.Contains(config, "k0rdent_kubernetes_cluster.storage") || !strings.Contains(config, `ephemeral "k0rdent_cluster_kubeconfig" "storage"`) {
			t.Errorf("the configuration doesn't use the full example's cluster:\n%s", config)
		}
	}
	if !strings.Contains(override, "hashicorp/kubernetes") {
		t.Errorf("the override names no kubernetes provider: %s", override)
	}
	if _, _, err := storageClaimConfig([]byte("locals {}\n"), false); err == nil {
		t.Error("an example without the hand-off was accepted")
	}
	t.Run("pod sleep changed", func(t *testing.T) {
		changed := strings.Replace(string(example), exampleSleep, "exec sleep 3601", 1)
		config, override, err := storageClaimConfig([]byte(changed), false)
		want := "the storage example's pod no longer runs " + exampleSleep
		if err == nil || err.Error() != want || config != "" || override != "" {
			t.Fatalf("got config %q, override %q, error %v, want empty outputs and %q", config, override, err, want)
		}
	})
}

func TestStorageClaimSwitch(t *testing.T) {
	for _, tc := range []struct {
		claim, off, keep string
		on, refused      bool
	}{{"", "", "", false, false}, {"0", "file_store", "1", false, false}, {"1", "", "0", true, false},
		{"1", "file_store", "", false, true}, {"1", "", "1", false, true}, {"yes", "", "", false, true}} {
		t.Run(fmt.Sprintf("%+v", tc), func(t *testing.T) {
			t.Setenv(StorageClaimVariable, tc.claim)
			t.Setenv("REAL_API_BUILD_OFF", tc.off)
			t.Setenv("REAL_API_KEEP", tc.keep)
			hw := &hwRun{}
			if err := hw.readSwitches(); (err != nil) != tc.refused || hw.claim != tc.on {
				t.Errorf("claim %t, error %v", hw.claim, err)
			}
		})
	}
}

// A host group holds every pool of its type, at the default size where the
// example names none. So the full example's own cluster needs 3 servers here.
func TestStorageClaimPreflightCountsServers(t *testing.T) {
	kubectlScript(t, "exit 0")
	cp := k0rdent.ClusterTypeNodePool{Id: "control-plane", Role: k0rdent.NodePoolRoleControlPlane, NodeCountMin: new(int32(1)), NodeCountMax: new(int32(3)), NodeCountDefault: new(int32(1))}
	workers := k0rdent.ClusterTypeNodePool{Id: "workers", Role: k0rdent.NodePoolRoleWorker, NodeCountMin: new(int32(0)), NodeCountMax: new(int32(32)), NodeCountDefault: new(int32(1))}
	fixed := workers
	fixed.NodeCountMax = new(int32(1))
	startsAtOne, startsAtTwo := workers, workers
	startsAtOne.NodeCountMin, startsAtTwo.NodeCountMin = new(int32(1)), new(int32(2))
	largeControl := cp
	largeControl.NodeCountMin, largeControl.NodeCountDefault = new(int32(3)), new(int32(3))
	for _, tc := range []struct {
		name    string
		pools   []k0rdent.ClusterTypeNodePool
		budget  int64
		refused bool
	}{
		{"fits 3", []k0rdent.ClusterTypeNodePool{cp, workers}, 3, false},
		{"2 is too few", []k0rdent.ClusterTypeNodePool{cp, workers}, 2, true},
		{"worker can't grow", []k0rdent.ClusterTypeNodePool{cp, fixed}, 3, true},
		{"no worker", []k0rdent.ClusterTypeNodePool{cp}, 3, true},
		{"three control planes", []k0rdent.ClusterTypeNodePool{largeControl, workers}, 12, true},
		{"a worker minimum makes 4", []k0rdent.ClusterTypeNodePool{cp, startsAtOne}, 12, true},
		{"grows from 2", []k0rdent.ClusterTypeNodePool{cp, startsAtTwo}, 12, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			hw := &hwRun{o: newOutput(&out, &out), r: &tfRun{results: filepath.Join(t.TempDir(), "results")}, claim: true, onSwitches: slices.Clone(hwBuildOn)}
			err := hw.planWalkthrough(tc.pools, tc.budget)
			if (err != nil) != tc.refused {
				t.Fatalf("error %v, want refused %t", err, tc.refused)
			}
			if err == nil && (hw.layout.Baseline != 3 || hw.layout.Create != 2 || hw.layout.Grow != 3) {
				t.Errorf("servers per phase %+v, want 3 for the full example, then 2 and 3", hw.layout)
			}
		})
	}
}

// workerWithStub is a worker cluster whose Terraform is a script.
func workerWithStub(t *testing.T, script string) (*workerCluster, func() string) {
	t.Helper()
	dir := t.TempDir()
	var out bytes.Buffer
	o := newOutput(&out, &out)
	r := &tfRun{o: o, dir: filepath.Join(dir, "real"), results: filepath.Join(dir, "results"), bin: testTerraformCLI(t, stub(t, dir, "tf", script))}
	c := &workerCluster{passed: map[string]bool{}, claim: true, repo: "../..", dir: filepath.Join(r.dir, hardwareMetadataDir),
		walkthroughRun: walkthroughRun{runner: r, mode: hwReal, hw: &hwRun{o: o, r: r, claim: true}}}
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeStorageClaim(c.repo, c.dir, false); err != nil {
		t.Fatal(err)
	}
	return c, func() string { return readText(r.results) }
}

func wantResults(t *testing.T, results string, want ...string) {
	t.Helper()
	for _, line := range want {
		if !regexp.MustCompile(`(?m)^` + strings.Replace(line, " ", " +real/", 1) + `( |$)`).MatchString(results) {
			t.Errorf("no %q in:\n%s", line, results)
		}
	}
}

func TestClusterIsMadeAloneWhenInitFails(t *testing.T) {
	c, results := workerWithStub(t, `case "$*" in
show*planned.tfplan) echo '{"format_version":"1.2"}' ;;
init*|show*) exit 1 ;;
esac`)
	c.create(t.Context())
	wantResults(t, results(), "FAIL "+workerInit, "FAIL "+workerApply, "FAIL "+claimMade, "PASS "+workerAlone)
	if !c.passed[workerReady] || hasStorageClaim(c.dir) {
		t.Errorf("ready %t, claim still configured %t", c.passed[workerReady], hasStorageClaim(c.dir))
	}
}

func TestBoundVolumeCountsWithoutThePod(t *testing.T) {
	const state = `{"format_version":"1.0","values":{"root_module":{"resources":[
{"address":"` + claimAddress + `","mode":"managed","type":"kubernetes_persistent_volume_claim_v1","values":{"spec":[{"volume_name":"pv-1","storage_class_name":"standard"}]}},
{"address":"` + podAddress + `","mode":"managed","type":"kubernetes_pod_v1","tainted":true,"values":{}}]}}}`
	c, results := workerWithStub(t, `case "$*" in
show*planned.tfplan) echo '{"format_version":"1.2"}' ;;
apply*) exit 1 ;;
show*) cat <<'EOF'
`+state+`
EOF
esac`)
	c.create(t.Context())
	wantResults(t, results(), "FAIL "+workerApply, "FAIL "+claimMade, "PASS "+claimBound, "FAIL "+claimChecks)
}

// TestGrowthNeedsUpdatedLabelsFirst checks that the pool already has the
// updated labels when growth starts. Applying labels during growth wouldn't
// test whether the pool keeps them.
func TestGrowthNeedsUpdatedLabelsFirst(t *testing.T) {
	c, results := workerWithStub(t, `case "$*" in
output*) echo '{"workers":{}}' ;;
show*planned.tfplan) echo '{"format_version":"1.2"}' ;;
show*) exit 1 ;;
esac`)
	c.mode, c.passed[workerReady] = hwFake, true
	c.examples = "../../examples/walkthrough"
	f := walkthrough.Reader(fullEverything, "test", "key", walkthrough.Picks{Region: "r", ClusterType: "t", Filtered: "t", Project: "p", Organization: "o"})
	c.layout = newPoolCheck(f, PoolWalkthroughLayout{Primary: "workers", Control: "cp", Initial: 1, Grown: 2})
	c.vars = f
	c.checkLabels(t.Context())
	c.grow(t.Context())
	wantResults(t, results(), "PASS "+poolStep+"update-apply", "FAIL "+poolStep+"update-state", "FAIL "+poolStep+"grow-apply")
	if _, checked := c.passed[poolStep+"update-state"]; !checked || c.passed[growServers] || c.passed[poolStep+"grow-apply"] {
		t.Errorf("growth needs a successful label check:\n%s", results())
	}
	if !strings.Contains(results(), "needs "+labelsUpdated) {
		t.Errorf("growth didn't wait for the labels:\n%s", results())
	}
}

func TestClaimHasToHoldInEveryPlan(t *testing.T) {
	c := &workerCluster{}
	c.noteClaim("first-replan", nil)
	if _, err := c.claimHeld("first"); err != nil {
		t.Errorf("a clean plan failed the claim: %v", err)
	}
	if _, err := c.claimHeld("last"); err == nil {
		t.Error("the claim passed without the last plan")
	}
	c.noteClaim("last-replan", []string{"check.pod_running is fail"})
	if _, err := c.claimHeld("last"); err == nil || !strings.Contains(err.Error(), "last: check.pod_running is fail") {
		t.Errorf("a stopped pod passed the claim: %v", err)
	}
}

// TestPlanTellsTheClaimApart checks that a stopped pod fails the claim check
// while the pool check passes. Without the claim context, the same plan fails.
func TestPlanTellsTheClaimApart(t *testing.T) {
	plan := restPlan(t)
	plan = strings.Replace(plan, `"checks":[`, `"checks":[{"address":{"to_display":"check.pod_running"},"status":"fail"},`, 1)
	for _, claim := range []bool{true, false} {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "plan.json"), plan)
		r := &tfRun{dir: dir, bin: testTerraformCLI(t, stub(t, t.TempDir(), "tf", "cat plan.json"))}
		w := walkthroughRun{runner: r, mode: hwReal, hw: &hwRun{land: lateLandscape()}}
		if claim {
			w.onClaim = func(string, []string) {}
		}
		judged := w.inspectPlan(t.Context(), r, dir, "x.tfplan", nil)
		why, told := judged.why, judged.claim
		if claim && (len(why) != 0 || len(told) != 1) || !claim && len(why) == 0 {
			t.Errorf("claim %t: reasons %q, told %q", claim, why, told)
		}
	}
}

func TestEveryNamedCheckIsRequired(t *testing.T) {
	results := filepath.Join(t.TempDir(), "results")
	hw := &hwRun{results: results, claim: true}
	names := WorkerClusterChecks()
	for _, name := range names[1:] {
		appendLine(results, "PASS  "+name+" 1s")
	}
	appendLine(results, "SKIP  "+names[0]+" no storage")
	if got := hw.missingChecks(); !slices.Equal(got, names[:1]) {
		t.Errorf("missing %v, want the skipped %s", got, names[0])
	}
	appendLine(results, "PASS  "+names[0])
	if got := hw.missingChecks(); len(got) != 0 {
		t.Errorf("missing %v with every check passed", got)
	}
}

func TestStorageClaimRefusesARegionWithoutStorage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"shareTypes":[],"totalCount":0,"offset":0,"limit":100}`)
	}))
	t.Cleanup(server.Close)
	api, err := k0rdent.NewClientWithResponses(server.URL, k0rdent.WithHTTPClient(server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	results := filepath.Join(t.TempDir(), "results")
	hw := &hwRun{o: newOutput(&out, &out), region: "r", claim: true, r: &tfRun{results: results}, onSwitches: slices.Clone(hwBuildOn)}
	if err := hw.preflightShareTypes(t.Context(), api); err == nil {
		t.Error("a run that has to test storage started without any")
	}
	if !strings.Contains(readText(results), "SKIP  "+StorageClaimSkip) {
		t.Errorf("no SKIP line: %s", readText(results))
	}
}

func TestWorkerCountsArePinned(t *testing.T) {
	for _, claim := range []bool{false, true} {
		f := walkthrough.Reader(fullEverything, "p", "key", walkthrough.Picks{})
		(&hwRun{claim: claim}).switches(&f, hwReal)
		if _, pinned := f.Settings["worker_counts"]; pinned != claim {
			t.Errorf("claim %t: worker_counts pinned %t", claim, pinned)
		}
	}
}

func TestGrowthIsExactlyOneToTwo(t *testing.T) {
	for _, tc := range []struct {
		layout PoolWalkthroughLayout
		ok     bool
	}{
		{PoolWalkthroughLayout{Control: "cp", Initial: 1, Grown: 2}, true},
		{PoolWalkthroughLayout{Control: "cp", Initial: 2, Grown: 3}, false},
		{PoolWalkthroughLayout{Control: "cp", Initial: 1, Grown: 3}, false},
		{PoolWalkthroughLayout{Initial: 1, Grown: 2}, false},
	} {
		if _, err := growthShown(tc.layout); (err == nil) != tc.ok {
			t.Errorf("%+v: error %v, want pass %t", tc.layout, err, tc.ok)
		}
	}
}

func TestWorkerClaimProofIncludesTerraformRetries(t *testing.T) {
	cluster := resourceName("kubernetes_cluster") + ".this[0]"
	state := fmt.Sprintf(`{"format_version":"1.0","values":{"root_module":{"resources":[{"address":%q},{"address":%q},{"address":%q}]}}}`, cluster, claimAddress, podAddress)
	c, _ := workerWithStub(t, fmt.Sprintf(`case "$1" in
show) printf '%%s\n' '%s' ;;
destroy) printf '%%s\n' '%s: Destroying...' ;;
esac`, state, cluster))
	write(t, filepath.Join(c.runner.dir, workerApply+"-try-1.log"), cluster+": Creation complete\n"+claimAddress+": Creation complete\n")
	write(t, filepath.Join(c.runner.dir, workerApply+".log"), podAddress+": Creation complete\n")
	write(t, filepath.Join(c.runner.dir, workerDestroy+"-try-1.log"), podAddress+": Destruction complete\n"+claimAddress+": Destruction complete\n")
	if _, err := c.checkClaimMade(); err != nil {
		t.Error(err)
	}
	c.mode, c.passed[claimMade] = hwFake, true
	c.destroy(t.Context())
	if !c.passed[claimDestroyed] {
		t.Error("the destroy didn't recognize the claim and pod deletions from its first try")
	}
}
