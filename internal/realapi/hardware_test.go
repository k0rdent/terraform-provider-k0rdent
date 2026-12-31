//go:build unix

package realapi

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testutil"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/walkthrough"
)

func TestGrowRefusesUnsafePoolID(t *testing.T) {
	dir := t.TempDir()
	pool := "worker}\ninjected = true"
	state := `{"values":{"root_module":{"resources":[{"mode":"managed","type":"k0rdent_instance_group","values":{"node_pool":{` +
		strconv.Quote(pool) + `:{"size":1}}}}]}}}`
	tf := stub(t, dir, "tf", "cat <<'EOF'\n"+state+"\nEOF")
	err := (&hwRun{}).grow(&tfRun{bin: testTerraformCLI(t, tf)}, dir)
	if err == nil {
		t.Fatal("grow accepted a pool ID that can inject tfvars")
	}
	t.Logf("grow error: %v", err)
	if _, err := os.Stat(filepath.Join(dir, "terraform.tfvars")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("grow wrote tfvars for an unsafe pool ID: %v", err)
	}
}

func TestGrowRejectsInvalidPoolName(t *testing.T) {
	for _, c := range []struct {
		name, pool string
		valid      bool
	}{
		{name: "dot", pool: "bad.pool"},
		{name: "empty", pool: ""},
		{name: "numeric", pool: "01"},
		{name: "leading hyphen", pool: "-workers"},
		{name: "trailing hyphen", pool: "workers-"},
		{name: "too long", pool: strings.Repeat("a", 64)},
		{name: "one letter", pool: "a", valid: true},
		{name: "maximum length", pool: strings.Repeat("a", 63), valid: true},
		{name: "valid", pool: "workers-1", valid: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			state := `{"values":{"root_module":{"resources":[{"mode":"managed","type":"k0rdent_instance_group","values":{"node_pool":{` +
				strconv.Quote(c.pool) + `:{"size":2}}}}]}}}`
			tf := stub(t, dir, "tf", "cat <<'EOF'\n"+state+"\nEOF")
			err := (&hwRun{}).grow(&tfRun{bin: testTerraformCLI(t, tf)}, dir)
			tfvars := filepath.Join(dir, "terraform.tfvars")
			if !c.valid {
				if err == nil || !strings.Contains(err.Error(), strconv.Quote(c.pool)) {
					t.Fatalf("grow accepted invalid pool %q or returned an error that does not name it: %v", c.pool, err)
				}
				if _, statErr := os.Stat(tfvars); !errors.Is(statErr, os.ErrNotExist) {
					t.Errorf("grow wrote tfvars for invalid pool %q", c.pool)
				}
				return
			}
			if err != nil {
				t.Fatalf("grow rejected valid pool %q: %v", c.pool, err)
			}
			body, readErr := os.ReadFile(tfvars)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if want := fmt.Sprintf("worker_counts = { %q = 3 }\n", c.pool); string(body) != want {
				t.Errorf("tfvars = %q, want %q", body, want)
			}
		})
	}
}

func TestHardwareStepsPassedRequiresBothWalkthroughJournals(t *testing.T) {
	for _, tc := range []struct {
		name, fake, real, results string
		want                      bool
	}{
		{name: "both passed", fake: "look 0\n", real: "look 0\n", results: "PASS build\n", want: true},
		{name: "no worker pool", fake: "look 0\n", real: "look 0\n", results: "PASS build\nSKIP pool metadata no worker-role pool\n", want: true},
		{name: "fake journal empty", real: "look 0\n", results: "PASS build\n"},
		{name: "real journal empty", fake: "look 0\n", results: "PASS build\n"},
		{name: "a result failed", fake: "look 0\n", real: "look 0\n", results: "PASS build\nFAIL real/look\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for side, journal := range map[string]string{"fake": tc.fake, "real": tc.real} {
				if err := os.Mkdir(filepath.Join(dir, side), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, side, "steps"), []byte(journal), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			results := filepath.Join(dir, "results.txt")
			if err := os.WriteFile(results, []byte(tc.results), 0o600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if got := hardwareStepsPassed(newOutput(&out, &out), dir, results); got != tc.want {
				t.Errorf("hardwareStepsPassed = %t, want %t. Output: %s", got, tc.want, out.String())
			}
		})
	}
}

// TestHardwareAgainstAStandIn runs hardware mode against the fake standing in
// for a landscape, each in its own copy of the tree
// against its own stand-in, so nothing here needs hardware:
//
//   - a run that passes writes ci/real-api/hardware-record.json, naming the
//     resources it created, and prints a line while Terraform waits.
//   - a run can pass when the landscape returns a field the fake omits. The
//     record doesn't qualify as release evidence. Once the list accepts the
//     field, recheck the recording only for the original provider.
//   - runs with no share types record the other resources, with both worker minima.
//   - a run with REAL_API_BUILD_OFF="cluster vpc_peering file_store" runs the
//     instance group alone, grows it by one, and merges what it covers into a
//     record an earlier run on the same code wrote.
//   - a run with REAL_API_STORAGE_CLAIM=1 adds the volume claim to the worker
//     cluster, reports every named check, and never holds more than 3 servers.
//     When the claim is refused, the checks that don't need it still run.
//   - a run whose credential has a role on one project reads nothing of the
//     organization, both recordings hold the same calls, and no cluster or
//     worker is asked for before a server is free.
//   - a run on a type with one worker at most empties the pool and grows it back.
//   - a run stopped while its cluster is being created waits for the cluster
//     before it deletes it.
//   - a run killed while it creates stops Terraform, destroys what it made,
//     and leaves results.txt saying so.
//   - a run stopped with ctrl-C does the same, with one interrupt to
//     Terraform, and says what's left.
//   - a run whose landscape goes away while it creates lists what it left,
//     with each id and the command that removes it.
//   - a run with failed look steps refuses to write a hardware record.
//
// The provider polls every 5s, so a create in the run that passes outlasts
// the 10s Terraform waits before it says "Still creating", and a kill has a
// poll to land in. The run whose landscape goes away polls every second.
func TestHardwareAgainstAStandIn(t *testing.T) {
	if os.Getenv("REAL_API_HARDWARE_TEST") != "1" {
		t.Skip("make real-api-check-hardware-test sets REAL_API_HARDWARE_TEST=1")
	}
	work := t.TempDir()
	tree := copyTree(t, filepath.Join(work, "tree"))
	// The provider and fakedrift are compiled once here, so each run's own
	// builds compile only this module's packages.
	for _, args := range [][]string{{"-o", filepath.Join(work, "fakeapi"), "./internal/tools/fakeapi"},
		{"-o", filepath.Join(work, "realapi"), "./internal/tools/realapi"}, {".", "./internal/tools/fakedrift"}} {
		cmd := exec.Command("go", append([]string{"build"}, args...)...)
		cmd.Dir = tree
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go build %s: %v: %s", strings.Join(args, " "), err, b)
		}
	}
	s := func(name, latency, poll string) *scenario {
		return &scenario{t: t, work: work, tree: tree, name: name, latency: latency, poll: poll}
	}
	t.Run("passes", func(t *testing.T) {
		t.Parallel()
		checkPassingHardwareRun(t, s("pass", "50ms", "5s"))
	})
	t.Run("file store refused", func(t *testing.T) {
		t.Parallel()
		checkRefusedWalkthroughStore(t, s("file-store-refused", "50ms", "1s"), http.MethodPost)
	})
	t.Run("file store stuck deleting", func(t *testing.T) {
		t.Parallel()
		sc := s("file-store-stuck", "50ms", "1s")
		// Keep a cluster, but omit consumers so a failed store destroy
		// doesn't also keep an instance group on Terraform's graph.
		sc.off = "instance_group vpc_peering"
		checkRefusedWalkthroughStore(t, sc, http.MethodDelete)
	})
	t.Run("fake drift alone", func(t *testing.T) {
		t.Parallel()
		checkDriftDoesNotFailTheRun(t, s("drift", "50ms", "1s"))
	})
	for _, minimum := range []int{0, 1} {
		t.Run(fmt.Sprintf("zero-share-types/minimum-%d", minimum), func(t *testing.T) {
			t.Parallel()
			checkHardwareRunWithoutShareTypes(t, s(fmt.Sprintf("no-storage-%d", minimum), "0s", "1s"), minimum)
		})
	}
	t.Run("node failure keeps baseline", func(t *testing.T) {
		t.Parallel()
		checkNodeFailureKeepsBaseline(t, s("node-failure", "0s", "1s"))
	})
	for _, outcome := range []string{"success", "refused", "failed", "stopped", "one-version", "gpu-chain", "gpu-minlower", "published", "deprecated", "withdrawn", "replaced", "missing-default", "configured-default", "external-upgrade"} {
		t.Run("version-upgrade/"+outcome, func(t *testing.T) {
			t.Parallel()
			checkHardwareVersionUpgrade(t, s("version-"+outcome, "50ms", "1s"), outcome)
		})
	}
	t.Run("control-plane-only", func(t *testing.T) {
		t.Parallel()
		checkControlPlaneOnlyHardwareRun(t, s("control-plane-only", "0s", "1s"))
	})
	t.Run("storage claim", func(t *testing.T) {
		t.Parallel()
		checkWorkerClusterRun(t, s("storage-claim", "50ms", "1s"))
	})
	t.Run("storage without a default class", func(t *testing.T) {
		t.Parallel()
		checkTestStorageClass(t, s("storage-class-fallback", "50ms", "1s"), true, false)
	})
	t.Run("storage provisioner never ready", func(t *testing.T) {
		t.Parallel()
		checkTestStorageClass(t, s("storage-provisioner-unready", "50ms", "1s"), true, true)
	})
	t.Run("peering connection fails", func(t *testing.T) {
		t.Parallel()
		checkFailedPeeringProbe(t, s("peering-failure", "50ms", "1s"))
	})
	t.Run("peering image pull fails", func(t *testing.T) {
		t.Parallel()
		checkPeeringPullFailure(t, s("peering-pull-failure", "50ms", "1s"))
	})
	t.Run("storage claim refused", func(t *testing.T) {
		t.Parallel()
		checkRefusedClaimKeepsPoolChecks(t, s("storage-claim-refused", "50ms", "1s"))
	})
	t.Run("storage claim after refusals", func(t *testing.T) {
		t.Parallel()
		checkRefusalsKeepLaterChecks(t, s("storage-claim-refusals", "50ms", "1s"))
	})
	t.Run("project role", func(t *testing.T) {
		t.Parallel()
		checkProjectRoleRun(t, s("project-role", "50ms", "1s"))
	})
	t.Run("one worker at most", func(t *testing.T) {
		t.Parallel()
		checkOneWorkerRun(t, s("one-worker", "50ms", "1s"))
	})
	t.Run("stopped while creating", func(t *testing.T) {
		t.Parallel()
		checkRunStoppedWhileCreating(t, s("stopped-creating", "400ms", "5s"))
	})
	t.Run("separate storage", func(t *testing.T) {
		t.Parallel()
		checkTestStorageClass(t, s("separate-storage", "50ms", "1s"), false, false)
	})
	t.Run("group-only", func(t *testing.T) {
		t.Parallel()
		checkGroupOnlyHardwareRun(t, s("group-only", "50ms", "1s"))
	})
	t.Run("networks only", func(t *testing.T) {
		t.Parallel()
		checkNetworksOnlyHardwareRun(t, s("networks-only", "50ms", "1s"))
	})
	t.Run("killed", func(t *testing.T) {
		t.Parallel()
		checkTerminatedHardwareRun(t, s("kill", "400ms", "5s"))
	})
	t.Run("ctrl-c", func(t *testing.T) {
		t.Parallel()
		checkInterruptedHardwareRun(t, s("ctrl-c", "400ms", "5s"))
	})
	t.Run("gone", func(t *testing.T) {
		t.Parallel()
		checkHardwareRunAfterLandscapeLoss(t, s("gone", "400ms", "1s"))
	})
	t.Run("failed step", func(t *testing.T) {
		t.Parallel()
		checkFailedHardwareRun(t, s("failed-step", "50ms", "1s"))
	})
}

func checkRefusedWalkthroughStore(t *testing.T, sc *scenario, method string) {
	t.Helper()
	sc.refuseStore = method
	sc.prepare(t)
	list := filepath.Join(sc.dir, "sweep-list")
	if err := StartHardwareSweep(list, "fixture", sc.landURL); err != nil {
		t.Fatal(err)
	}
	sc.extra = map[string]string{HardwareSweepNames: list, HardwareSweepRun: "fixture"}
	sc.run(t)
	if sc.wait() == 0 {
		t.Fatal("a refused file store passed hardware mode")
	}
	sc.says(regexp.QuoteMeta(WalkthroughFileStoreFailure + `file store "`))
	if _, err := os.Stat(sc.record); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed file store wrote release evidence: %v", err)
	}
}

func checkNodeFailureKeepsBaseline(t *testing.T, sc *scenario) {
	t.Helper()
	sc.rejectNodes = true
	sc.start(t)
	if code := sc.wait(); code == 0 {
		t.Fatal("hardware accepted a forbidden workload kubeconfig")
	}
	sc.passed("real/full-everything-apply", "real/full-everything-replan", "real/full-everything-destroy", "real/pool-metadata-destroy")
	sc.says(`FAIL +real/full-everything-pool-create-nodes .*HTTP 403`)
	log := sc.read("real", "full-everything-apply.log")
	for _, resource := range []string{"instance_group", "vpc_peering", "file_store"} {
		created := slices.ContainsFunc(createdLine.FindAllStringSubmatch(log, -1), func(m []string) bool {
			return m[1] == "k0rdent_"+resource
		})
		if !created {
			t.Errorf("baseline never created %s before the Node failure", resource)
		}
	}
	sc.leftNothing()
}

func checkControlPlaneOnlyHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.prepare(t)
	sc.clusterType = controlPlaneOnlyType
	sc.run(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("control-plane-only hardware run exited %d:\n%s", code, sc.output())
	}
	sc.says(`SKIP +pool metadata +no worker-role pool`)
	sc.passed("real/full-everything-apply", "real/full-everything-replan", "real/full-everything-destroy", "record")
	var r HardwareRecord
	if err := readJSON(filepath.Dir(sc.record), filepath.Base(sc.record), &r); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(r.Build["pool_metadata"], "skipped, no worker-role pool") ||
		!containsAll(r.Covered, []string{"k0rdent_kubernetes_cluster", "k0rdent_instance_group", "k0rdent_vpc_peering", "k0rdent_file_store"}) {
		t.Fatalf("control-plane-only record lost baseline coverage: build %v, covered %v", r.Build, r.Covered)
	}
	sc.leftNothing()
}

func TestFullWalkthroughRecordsItsClustersInstances(t *testing.T) {
	const uid = "22222222-2222-4222-8222-222222222222"
	const plan = `{
  "prior_state":{"values":{"root_module":{"resources":[
    {"address":"k0rdent_kubernetes_cluster.this[0]","values":{"uid":"` + uid + `"}}
  ]}}},
  "variables":{"cluster_type":{"value":"test-type"},"cluster_type_version":{"value":"` + uid + `"}},
  "output_changes":{"cluster_type":{"after":{"id":"test-type","in_use":"version ` + uid + `, pinned",
    "versions":{"` + uid + `":"version 2, Kubernetes not given"}}}}
}`
	for _, tc := range []struct {
		name   string
		mode   side
		build  bool
		answer string
		fails  bool
	}{
		{"fake cluster", hwFake, true, `{"instances":[{"clusterUuid":"` + uid + `"}]}`, false},
		{"real cluster", hwReal, true, `{"instances":[{"clusterUuid":"` + uid + `"}]}`, false},
		{"empty fake cluster list", hwFake, true, `{"instances":[]}`, true},
		{"empty real cluster list", hwReal, true, `{"instances":[]}`, false},
		{"networks only", hwFake, false, `{"instances":[]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var lists atomic.Int32
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/v1/regions/global/auth/token":
					fmt.Fprint(w, `{"access_token":"stand-in-token","expires_in":3600,"token_type":"Bearer"}`)
				case typePath("test-type") + "/versions":
					fmt.Fprint(w, `{"versions":[{"versionId":"`+uid+`","status":"available","version":2}]}`)
				case typePath("test-type") + "/versions/" + uid:
					fmt.Fprint(w, `{"versionId":"`+uid+`","status":"available","version":2}`)
				case "/v1/regions/local/projects/p/compute/instances":
					lists.Add(1)
					if got := r.URL.Query().Get("clusterUuid"); got != uid {
						t.Errorf("clusterUuid = %q, want %q", got, uid)
					}
					fmt.Fprint(w, tc.answer)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer s.Close()
			dir := t.TempDir()
			tf := stub(t, dir, "tf", "cat <<'EOF'\n"+plan+"\nEOF")
			r := &tfRun{dir: dir, bin: testTerraformCLI(t, tf), o: newOutput(io.Discard, io.Discard),
				env: env(map[string]string{envVar("ENDPOINT"): s.URL, envVar("CLIENT_ID"): "id", envVar("CLIENT_SECRET"): "secret"})}
			w := walkthroughRun{runner: r, mode: tc.mode, build: map[string]bool{"cluster": tc.build}, pick: walkthrough.Picks{Region: "local", Project: "p"}}
			if err := w.proveFullWalkthrough(t.Context(), dir, "replan.tfplan"); (err != nil) != tc.fails {
				t.Errorf("proveFullWalkthrough = %v, want failure %t", err, tc.fails)
			}
			var wantReads int32
			if tc.build {
				wantReads = 1
			}
			if got := lists.Load(); got != wantReads {
				t.Errorf("made %d cluster instance reads, want %d", got, wantReads)
			}
		})
	}
}

func checkPassingHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.start(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("a run against the stand-in exited %d:\n%s", code, sc.output())
	}
	sc.passed("preflight", "build", "real/look", "real/full-everything-apply", "real/full-everything-replan",
		"real/full-everything-destroy", "real/look-destroy", "fake drift", "record")
	for _, side := range []string{"fake", "real"} {
		sc.passed(side+"/"+HardwareCatalogProof, side+"/"+HardwarePeeringProof)
		checkPeeringProbeRuleCount(t, sc.read(side, "full-everything-apply.log"))
	}
	sc.says("the file store has the requested capacity, an export and matching Terraform reads")
	checkHardwarePoolSteps(t, sc)
	sc.says(`real/full-everything(-pool-hosts)?-apply: [0-9]+[sm] so far, still creating k0rdent_`, "nothing left on "+sc.host+" from this run")
	sc.leftNothing()
	var r HardwareRecord
	if err := readJSON(filepath.Dir(sc.record), filepath.Base(sc.record), &r); err != nil {
		t.Fatalf("a run that passed wrote no record: %v", err)
	}
	want := []string{"k0rdent_file_store", "k0rdent_instance_group", "k0rdent_kubernetes_cluster", "k0rdent_subnet", "k0rdent_vpc_peering"}
	raw := []byte(readText(sc.record))
	switch {
	case !containsAll(r.Covered, want):
		t.Errorf("covered %q, want at least %q", r.Covered, want)
	case r.Landscape != "stand-in" || r.APIVersion != "v1.3.0-rc.5" || r.APIVersionSource != "stated by the runner":
		t.Errorf("landscape or API version wrong: %+v", r)
	case r.Build["webhook"] != "off, kind covers it" || r.Build["file_store"] != "on":
		t.Errorf("build switches wrong: %v", r.Build)
	case bytes.Contains(raw, []byte("127.0.0.1")):
		t.Error("the record names the host")
	}
	sc.unlocked()
}

func checkHardwarePoolSteps(t *testing.T, sc *scenario) {
	t.Helper()
	if sc.clusterType != "" {
		sc.passed("real/full-everything-pool-grow-worker")
	}
	steps := []string{"create-state", "create-nodes", "update-apply", "update-replan", "update-state", "update-nodes", "cleared-taint",
		"grow-apply", "grow-replan", "grow-state", "grow-nodes", "node-local-replan", "node-local"}
	if sc.clusterType == "" {
		steps = append(steps, "drain-system-apply")
	}
	for _, side := range []string{"fake", "real"} {
		sc.passed(side+"/pool-metadata-apply", side+"/pool-metadata-destroy")
		for _, step := range steps {
			name := side + "/full-everything-pool-" + step
			sc.passed(name)
			for _, line := range strings.Split(sc.output(), "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "PASS  "+name+" ") {
					t.Log(strings.TrimSpace(line))
					break
				}
			}
		}
	}
}

// On 2026-12-16, production returned {"shareTypes":[],"totalCount":0,"offset":0,"limit":100}
// for a paged request to /v1/regions/global/storage/share-types.
const emptyShareTypePage = `{"shareTypes":[],"totalCount":0,"offset":0,"limit":100}`

func checkHardwareRunWithoutShareTypes(t *testing.T, sc *scenario, minimum int) {
	t.Helper()
	sc.prepare(t)
	sc.clusterType = fmt.Sprintf("walkthrough-one-worker-minimum-%d", minimum)
	seedHardwareClusterType(t, sc, minimum)
	sc.withoutShareTypes(t)
	sc.withLateEndpoint(t)
	// Each of these would leave something out of the run or its plans.
	sc.extra = map[string]string{"TF_VAR_subnets": "{}", "TF_VAR_quota_checks": "false", "TF_CLI_ARGS_plan": "-refresh=false", envVar("OPERATION_TIMEOUT"): "5h"}
	sc.run(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("worker minimum %d: hardware mode exited %d:\n%s", minimum, code, sc.output())
	}
	sc.passed("preflight", "real/look", "real/full-everything-apply", "real/full-everything-replan",
		"real/full-everything-destroy", "fake drift", "record")
	checkHardwarePoolSteps(t, sc)
	sc.says(`full-everything-replan: .*api_endpoint has (\S+), want https://`, "real/full-everything-replan: plan [0-9]+ is quiet and complete, after [1-9][0-9]* refreshes")
	for _, dir := range []string{fullEverything, hardwareMetadataDir} {
		if got := strings.Count(sc.read("real", filepath.Join(dir, "main.tf")), `create = "5h"`); got != 2 {
			t.Errorf("%s gives %d resources the run's time limit, want 2", dir, got)
		}
	}
	checkUnmodifiedHardwareLook(t, sc)
	sc.says(regexp.QuoteMeta(UpgradeStorageSkip))
	sc.says("storage not proven because the region reports zero share types")
	sc.leftNothing()
	r := checkNoShareTypeRecord(t, sc)
	for _, line := range strings.Split(sc.output(), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, UpgradeStorageSkip) || strings.HasPrefix(line, "PASS  real/look ") ||
			strings.HasPrefix(line, "PASS  real/full-everything-") ||
			strings.HasPrefix(line, "PASS  fake drift") || strings.HasPrefix(line, "PASS  record") {
			t.Log(line)
		}
	}
	t.Logf("hardware record covered: %s", strings.Join(r.Covered, ", "))
}

func (sc *scenario) withoutShareTypes(t *testing.T) {
	t.Helper()
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	land := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/regions/us-texas-1/storage/share-types" {
			w.Header().Set("Content-Type", "application/json")
			query := r.URL.Query()
			switch {
			case len(query) == 0:
				_, _ = fmt.Fprint(w, `{"shareTypes":[]}`)
			case query.Get("includeTotal") == "true" && query.Get("limit") != "" && query.Get("offset") == "0":
				_, _ = fmt.Fprint(w, emptyShareTypePage)
			default:
				http.Error(w, "unexpected share-type query: "+r.URL.RawQuery, http.StatusBadRequest)
			}
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(land.Close)
	sc.landURL, sc.host = land.URL, strings.TrimPrefix(land.URL, "http://")
}

// withLateEndpoint reports a cluster's API endpoint once the apply that created
// the cluster has ended, so its state has none.
func (sc *scenario) withLateEndpoint(t *testing.T) {
	t.Helper()
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }, ModifyResponse: func(resp *http.Response) error {
		path := resp.Request.URL.Path
		if resp.Request.Method != http.MethodGet || filepath.Base(filepath.Dir(path)) != "clusters" || resp.StatusCode != http.StatusOK {
			return nil
		}
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		var cluster map[string]any
		if err = json.Unmarshal(raw, &cluster); err != nil {
			return err
		}
		apply := fullEverything + "-apply.log"
		if strings.HasSuffix(path, "-pool-walkthrough") {
			apply = workerApply + ".log"
		}
		control, ok := cluster["controlPlane"].(map[string]any)
		switch {
		case !ok || cluster["state"] != "active":
		case !strings.Contains(sc.read("real", apply), "Apply complete"):
			delete(control, "endpoint")
		default:
			// The endpoint is the one the cluster's credentials name.
			token := strings.TrimPrefix(resp.Request.Header.Get("Authorization"), "Bearer ")
			var status int
			var config []byte
			for range 10 { // the fake answers 404 for the first reads
				if status, config, err = call(token, http.MethodGet, upstream.String()+path+"/kubeconfig", nil); err != nil {
					return err
				}
				if status != http.StatusNotFound {
					break
				}
			}
			if status == http.StatusOK {
				server, _, accessErr := clusterAccess(config)
				if accessErr != nil {
					return accessErr
				}
				control["endpoint"] = map[string]any{"url": server}
			} else {
				delete(control, "endpoint") // not there yet either
			}
		}
		if raw, err = json.Marshal(cluster); err != nil {
			return err
		}
		resp.Body, resp.ContentLength = io.NopCloser(bytes.NewReader(raw)), int64(len(raw))
		resp.Header.Set("Content-Length", strconv.Itoa(len(raw)))
		return nil
	}}
	land := httptest.NewServer(proxy)
	t.Cleanup(land.Close)
	sc.landURL, sc.host = land.URL, strings.TrimPrefix(land.URL, "http://")
}

func checkUnmodifiedHardwareLook(t *testing.T, sc *scenario) {
	t.Helper()
	look := filepath.Join(sc.runDir(), "real", "look")
	original := filepath.Join(sc.repo, "examples", "walkthrough", "look", "main.tf")
	copied := filepath.Join(look, "main.tf")
	if source := readText(original); source == "" || readText(copied) != source {
		t.Errorf("hardware look/ main.tf differs from the walkthrough source")
	}
	entries, err := os.ReadDir(look)
	if err != nil {
		t.Fatal(err)
	}
	var configs []string
	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tf.json") {
			configs = append(configs, name)
		}
	}
	if !slices.Equal(configs, []string{"main.tf"}) {
		t.Errorf("hardware look/ configuration files = %v, want only the original main.tf", configs)
	}
	landLook := filepath.Join(sc.runDir(), "real", "look.log")
	const read = `data.k0rdent_share_types.all["us-texas-1"]: Read complete`
	sc.has(landLook, regexp.QuoteMeta(read))
	if !t.Failed() {
		t.Log("real/look/ contains only the unmodified main.tf")
		t.Log(read)
	}
}

func checkNoShareTypeRecord(t *testing.T, sc *scenario) HardwareRecord {
	t.Helper()
	var r HardwareRecord
	if err := readJSON(filepath.Dir(sc.record), filepath.Base(sc.record), &r); err != nil {
		t.Fatal(err)
	}
	gaps := []string{"k0rdent_instance_group", "k0rdent_subnet", "k0rdent_vpc_peering"}
	if slices.Contains(r.Covered, "k0rdent_file_store") || !containsAll(r.Covered, gaps) {
		t.Fatalf("hardware record coverage = %v, want all of %v without file_store", r.Covered, gaps)
	}
	if r.Build["file_store"] != "off, zero share types" {
		t.Fatalf("hardware record did not log why file_store was omitted: %+v", r.Build)
	}
	return r
}

func seedHardwareClusterType(t *testing.T, sc *scenario, minimum int) {
	t.Helper()
	seedHardwareWorkers(t, sc, minimum, 32)
}

func seedHardwareWorkers(t *testing.T, sc *scenario, minimum, maximum int) {
	t.Helper()
	seedHardwareVersions(t, sc, minimum, maximum, 5)
}

func seedHardwareVersions(t *testing.T, sc *scenario, minimum, maximum, versions int, extra ...map[string]any) {
	t.Helper()
	path := sc.landURL + "/v1/regions/us-texas-1/compute/cluster-types"
	const gpu = "/v1/regions/global/infrastructure/machine-types/gpu"
	body := map[string]any{
		"id": sc.clusterType, "status": "available", "displayName": "Hardware release fixture",
		"networkSchema": map[string]any{"vpcs": []map[string]string{{"id": "fabric"}}},
		"k8s":           map[string]any{"k0sVersion": "v1.35.0+k0s.0"},
	}
	pools := []map[string]any{
		{"id": "control-plane", "role": "control-plane", "nodeCountMin": 1, "nodeCountMax": 3, "nodeCountDefault": 1, "machineType": gpu},
	}
	pools = append(pools, map[string]any{"id": "workers", "role": "worker", "nodeCountMin": minimum, "nodeCountMax": maximum, "nodeCountDefault": 1, "machineType": gpu})
	body["nodePools"] = append(pools, extra...)
	token, err := sc.mintToken()
	if err != nil {
		t.Fatal(err)
	}
	post := func(endpoint string, payload any) {
		t.Helper()
		status, body, err := call(token, http.MethodPost, endpoint, payload)
		if err != nil || status != http.StatusCreated {
			t.Fatalf("seed hardware catalog: HTTP %d %v: %s", status, err, body)
		}
	}
	post(path, body)
	for version := 2; version <= versions; version++ {
		post(path+"/"+sc.clusterType+"/versions", map[string]string{"status": "available"})
	}
}

// checkNetworksOnlyHardwareRun is what a release runs beside its first cluster.
func checkNetworksOnlyHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.prepare(t)
	sc.off = "cluster vpc_security_groups instance_group file_store vpc_peering"
	sc.run(t)
	if code := sc.wait(); code != 0 {
		t.Fatalf("a run of the networks alone exited %d:\n%s", code, sc.output())
	}
	sc.passed("preflight", "build", "real/look", "real/full-everything-apply", "real/full-everything-replan",
		"real/full-everything-destroy", "real/look-destroy", "fake drift", "record")
	sc.says("this run creates: k0rdent_network k0rdent_security_group k0rdent_subnet", "nothing left on "+sc.host+" from this run")
	sc.leftNothing()
}

func checkGroupOnlyHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.prepare(t)
	code, err := TreeHash("code", sc.repo)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Dir(sc.record), filepath.Base(sc.record), HardwareRecord{Landscape: "stand-in", APIVersion: "v1.3.0-rc.5", APIVersionSource: "stated by the runner",
		Code: code, Covered: []string{"k0rdent_kubernetes_cluster"}, Ran: "2026-11-01T00:00:00Z",
		Runs: []HardwareRun{{ID: "rapi-hw-earlier", Ran: "2026-11-01T00:00:00Z", Covered: []string{"k0rdent_kubernetes_cluster"}}}}); err != nil {
		t.Fatal(err)
	}
	// file_store stays off: growing a group re-grants a file store to
	// the new host asynchronously, so the grow replan isn't empty yet.
	sc.off = "cluster vpc_peering file_store"
	sc.run(t)
	sc.waitFor(sc.out, "real/full-everything-apply passed")
	sc.namesWhatItIs()
	if code := sc.wait(); code != 0 {
		t.Fatalf("a run of the group alone exited %d:\n%s", code, sc.output())
	}
	sc.passed("preflight", "build", "real/look", "real/full-everything-apply", "real/full-everything-replan", "real/full-everything-grow-apply",
		"real/full-everything-grow-replan", "real/full-everything-destroy", "real/look-destroy", "fake drift", "record")
	sc.says("this run creates: k0rdent_instance_group k0rdent_network k0rdent_security_group k0rdent_subnet k0rdent_vpc_security_groups",
		"no cluster: the instance group runs alone, and grows by one host before the destroy", "nothing left on "+sc.host+" from this run")
	checkGroupOnlyApplies(t, sc)
	sc.leftNothing()
	var r HardwareRecord
	if err := readJSON(filepath.Dir(sc.record), filepath.Base(sc.record), &r); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, run := range r.Runs {
		ids = append(ids, run.ID)
	}
	switch {
	case !containsAll(r.Covered, []string{"k0rdent_kubernetes_cluster", "k0rdent_instance_group", "k0rdent_subnet"}):
		t.Errorf("the merged record covers %q", r.Covered)
	case r.Build["cluster"] != "off for this run" || r.Build["instance_group"] != "on":
		t.Errorf("build switches wrong: %v", r.Build)
	case r.Runs[len(r.Runs)-1].Build["cluster"] != "off for this run":
		t.Errorf("the run entry has no build switches: %+v", r.Runs[len(r.Runs)-1])
	case !slices.Equal(ids, []string{"rapi-hw-earlier", filepath.Base(sc.runDir())}):
		t.Errorf("runs %q, want the earlier run and this one", ids)
	}
	sc.unlocked()
}

func checkGroupOnlyApplies(t *testing.T, sc *scenario) {
	t.Helper()
	for _, side := range []string{"fake", "real"} {
		apply, grow := sc.read(side, "full-everything-apply.log"), sc.read(side, "full-everything-grow-apply.log")
		if !strings.Contains(apply, "k0rdent_instance_group.this[0]: Creation complete") || strings.Contains(apply, "k0rdent_kubernetes_cluster.this[0]: Creation complete") {
			t.Errorf("the %s side didn't create the group alone:\n%s", side, apply)
		}
		if !strings.Contains(grow, "k0rdent_instance_group.this[0]: Modifications complete") {
			t.Errorf("the grow apply did not scale the group on the %s side:\n%s", side, grow)
		}
	}
}

func checkTerminatedHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.start(t)
	sc.midCreate()
	if err := sc.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := sc.wait(); code != 143 {
		t.Fatalf("a killed run exited %d, want 143:\n%s", code, sc.output())
	}
	sc.has(filepath.Join(sc.runDir(), "results.txt"), "STOP  real/full-everything-apply")
	sc.has(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Interrupt received")
	sc.cleanedUp()
	sc.saysWhatIsLeft()
	if _, err := os.Stat(sc.record); err == nil {
		t.Error("a killed run wrote a record")
	}
	sc.unlocked()
}

func checkInterruptedHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	// A terminal's ctrl-C signals the whole foreground process group.
	// The run gets a group of its own here, as a terminal would give it,
	// and the interrupt goes to all of it. Two interrupts make Terraform
	// exit at once, which can lose the state of what it's creating.
	sc.start(t)
	sc.midCreate()
	if err := syscall.Kill(-sc.cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if code := sc.wait(); code != 130 {
		t.Fatalf("a run stopped with ctrl-C exited %d, want 130:\n%s", code, sc.output())
	}
	apply := sc.read("real", "full-everything-apply.log")
	if strings.Contains(apply, "Two interrupts received") {
		t.Errorf("ctrl-C reached Terraform twice:\n%s", apply)
	}
	sc.has(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Interrupt received")
	sc.cleanedUp()
	sc.saysWhatIsLeft()
	sc.unlocked()
}

func checkHardwareRunAfterLandscapeLoss(t *testing.T, sc *scenario) {
	t.Helper()
	sc.extra = map[string]string{readWaitVariable: "10"}
	sc.start(t)
	sc.midCreate()
	sc.stopLand()
	status, _, err := call("", http.MethodGet, sc.landURL+"/v1/regions", nil)
	if !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("request to stopped stand-in at %s got HTTP %d, error %v, want connection refused", sc.landURL, status, err)
	}
	if code := sc.wait(); code == 0 {
		t.Fatalf("a run whose landscape went away passed:\n%s", sc.output())
	}
	dir := filepath.Join(sc.runDir(), "real", "full-everything")
	sc.says("real/full-everything still holds, on "+sc.host+":", "could not read "+sc.host+" to check what's left there, outside state",
		"cd "+dir+" && TF_CLI_CONFIG_FILE="+filepath.Join(sc.runDir(), "terraform.rc")+" .* destroy")
	cmd := exec.Command(os.Getenv("TF_BIN"), "state", "list")
	cmd.Dir = dir
	held, err := cmd.Output()
	if err != nil {
		t.Fatalf("state list: %v", err)
	}
	var n int
	for _, a := range strings.Fields(string(held)) {
		if strings.HasPrefix(a, "data.") {
			continue
		}
		n++
		if !strings.Contains(sc.output(), "       "+a+"  id ") {
			t.Errorf("state holds %s, and the summary doesn't say so", a)
		}
	}
	if n == 0 {
		t.Error("the run's state holds nothing, so the summary has nothing to list")
	}
	// The apply fails once the landscape is gone, and the destroy after
	// it fails too: as the run's own step, or in the cleanup when the run
	// ends first.
	sc.has(filepath.Join(sc.runDir(), "results.txt"), `FAIL  (cleanup real/full-everything|real/full-everything-destroy)`)
	sc.unlocked()
}

func checkFailedHardwareRun(t *testing.T, sc *scenario) {
	t.Helper()
	sc.prepare(t)
	path := filepath.Join(sc.repo, "examples", "walkthrough", "look", "main.tf")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := []byte(`value       = [for o in data.k0rdent_organizations.all.organizations : "${o.id} (${coalesce(o.status, "unknown")})"]`)
	if !bytes.Contains(raw, old) {
		t.Fatal("look/main.tf no longer has the organizations output to empty")
	}
	raw = bytes.Replace(raw, old, []byte("value       = []"), 1)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	sc.run(t)
	if code := sc.wait(); code == 0 {
		t.Fatalf("a run with failed look steps passed:\n%s", sc.output())
	}
	results := filepath.Join(sc.runDir(), "results.txt")
	sc.has(results, `FAIL +fake/look( |-)`)
	sc.has(results, `FAIL +real/look( |-)`)
	sc.says(regexp.QuoteMeta("no record written: a step failed. " + hwRecordFile + " is unchanged"))
	if _, err := os.Stat(sc.record); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a run with failed steps left a hardware record: %v", err)
	}
	sc.unlocked()
}

func TestHardwareReleasesLockForInvalidTiming(t *testing.T) {
	repo := newTree(t)
	tf := stub(t, t.TempDir(), "tf", `[ "$1" = version ] && echo "Terraform v1.99.0" && exit 0; echo "tf $* must not run" >&2; exit 1`)
	clean(t, "TF_BIN", tf, provider.EnvVar("ENDPOINT"), "https://api.example.com", "REAL_API_CONFIRM", "api.example.com",
		provider.EnvVar("REGION"), "us-texas-1", provider.EnvVar("PROJECT"), "demo", provider.EnvVar("CLIENT_ID"), "id",
		provider.EnvVar("CLIENT_SECRET"), "secret", "REAL_API_CLUSTER_TYPE", "gpu-training", "REAL_API_VERSION", "v1.3.0-rc.5",
		"REAL_API_HEARTBEAT", "invalid")
	lock := filepath.Join(repo, realAPIDir, "hardware", "api.example.com.lock")
	code, out := runMain(t, repo, "hardware")
	if code == 0 || !strings.Contains(out, `REAL_API_HEARTBEAT is "invalid"`) {
		t.Fatalf("invalid heartbeat exited %d with output:\n%s", code, out)
	}
	if file, err := openHardwareLock(lock, "api.example.com"); err != nil {
		t.Errorf("the invalid heartbeat left the hardware lock held: %v", err)
	} else if err := file.Close(); err != nil {
		t.Fatal(err)
	}

	t.Setenv("REAL_API_HEARTBEAT", "0")
	t.Setenv("REAL_API_MINT_PACE", "invalid")
	code, out = runMain(t, repo, "hardware")
	if code == 0 || !strings.Contains(out, `REAL_API_MINT_PACE is "invalid"`) || strings.Contains(out, "holds") {
		t.Errorf("the corrected run did not reach the next timing check: exit %d\n%s", code, out)
	}
	if file, err := openHardwareLock(lock, "api.example.com"); err != nil {
		t.Errorf("the invalid mint pace left the hardware lock held: %v", err)
	} else if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestHardwarePreflightAcceptsNullClusters(t *testing.T) {
	const prefix = "/v1/regions/us-texas-1/projects/demo/"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/regions/global/auth/token":
			if _, writeErr := w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":900}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "/v1/regions":
			if _, writeErr := w.Write([]byte(`{"regions":[{"id":"us-texas-1","type":"regional"}]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "compute/clusters":
			if _, writeErr := w.Write([]byte(`{"clusters":null}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case "/v1/regions/us-texas-1/compute/cluster-types/gpu-training":
			if _, writeErr := w.Write([]byte(`{"versionId":"11111111-1111-1111-1111-111111111111","status":"available"}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()
	var out bytes.Buffer
	hw := &hwRun{o: newOutput(&out, &out), endpoint: server.URL, clientID: "id", secret: "secret",
		region: "us-texas-1", project: "demo", clusterType: "gpu-training", r: &tfRun{}}
	if err := hw.preflight(t.Context()); err != nil {
		t.Fatalf("preflight rejected an empty project: %v\n%s", err, out.String())
	}
}

func TestHardwarePreflightOmitsFileStoreOnlyWithCountedEmptyCatalog(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		empty      bool
	}{
		{name: "counted page", body: emptyShareTypePage, empty: true},
		{name: "no-parameter reply", body: `{"shareTypes":[]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if query := r.URL.Query(); query.Get("includeTotal") != "true" || query.Get("limit") != "100" || query.Get("offset") != "0" {
					t.Errorf("share-type query = %q, want the first counted page with limit 100", r.URL.RawQuery)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(server.Close)
			api, err := k0rdent.NewClientWithResponses(server.URL, k0rdent.WithHTTPClient(server.Client()))
			if err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			hw := &hwRun{o: newOutput(&out, &out), region: "global", onSwitches: []string{"file_store", "cluster"}}
			err = hw.preflightShareTypes(t.Context(), api)
			if !tc.empty && (err == nil || !strings.Contains(err.Error(), "no active share type")) {
				t.Errorf("preflight error = %v, want a refusal when the total is missing", err)
			} else if tc.empty && err != nil {
				t.Errorf("preflight rejected the counted empty catalog: %v", err)
			}
			vars := walkthrough.Tfvars{Settings: map[string]any{}}
			hw.switches(&vars, hwReal)
			if vars.Build["file_store"] == tc.empty || !vars.Build["cluster"] || hw.noShareTypes != tc.empty {
				t.Errorf("walkthrough switches = %v, proven empty = %t, want cluster enabled and proven empty = %t", vars.Build, hw.noShareTypes, tc.empty)
			}
		})
	}
}

func TestRowsRequiredLists(t *testing.T) {
	for _, key := range []string{"clusters", "instanceGroups"} {
		for _, tc := range []struct {
			name, value string
			wantError   bool
		}{
			{name: "null", value: "null"},
			{name: "empty", value: "[]"},
			{name: "absent", wantError: true},
			{name: "malformed", value: "{}", wantError: true},
		} {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				body := `{}`
				if tc.value != "" {
					body = fmt.Sprintf(`{%q:%s}`, key, tc.value)
				}
				got, err := rows([]byte(body), key)
				if tc.wantError && err == nil {
					t.Errorf("rows accepted %s", body)
				}
				if !tc.wantError && (err != nil || len(got) != 0) {
					t.Errorf("rows(%s) = %v, %v, want an empty list and no error", body, got, err)
				}
			})
		}
	}
}

func TestLandscapeLeftReadsAllPages(t *testing.T) {
	t.Parallel()
	const prefix = "/v1/regions/us-texas-1/projects/demo/"
	var offsets []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/regions/global/auth/token":
			if encodeErr := json.NewEncoder(w).Encode(map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900}); encodeErr != nil {
				t.Errorf("writing test response: %v", encodeErr)
			}
		case prefix + "networking/security-groups":
			offset := r.URL.Query().Get("offset")
			if offset == "" {
				offset = "0"
			}
			offsets = append(offsets, offset)
			rows := make([]map[string]any, 0, 100)
			if offset == "0" {
				for range 100 {
					rows = append(rows, map[string]any{"id": "unrelated"})
				}
			} else {
				rows = append(rows, map[string]any{"id": "rapi-hw-test-left"})
			}
			if encodeErr := json.NewEncoder(w).Encode(map[string]any{"securityGroups": rows, "totalCount": 101}); encodeErr != nil {
				t.Errorf("writing test response: %v", encodeErr)
			}
		case prefix + "compute/clusters":
			if _, writeErr := w.Write([]byte(`{"clusters":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "compute/instance-groups":
			if _, writeErr := w.Write([]byte(`{"instanceGroups":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "compute/instances":
			if _, writeErr := w.Write([]byte(`{"instances":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "storage/file-stores":
			if _, writeErr := w.Write([]byte(`{"fileStores":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "networking/networks":
			if _, writeErr := w.Write([]byte(`{"networks":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		case prefix + "networking/vpcs":
			if _, writeErr := w.Write([]byte(`{"vpcs":[]}`)); writeErr != nil {
				t.Errorf("writing test response: %v", writeErr)
			}
		default:
			http.Error(w, "unexpected path "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer server.Close()
	hw := &hwRun{endpoint: server.URL, clientID: "id", secret: "secret", region: "us-texas-1", project: "demo", id: "rapi-hw-test"}
	left, unread := hw.landscapeLeft()
	if !slices.Equal(offsets, []string{"0", "100"}) {
		t.Errorf("security-group offsets = %v, want both pages", offsets)
	}
	if !slices.Equal(left, []string{"security-groups rapi-hw-test-left"}) || len(unread) != 0 {
		t.Errorf("left = %v, unread = %v, want the second-page group and no unread collections", left, unread)
	}
}

// scenario is one hardware run against a stand-in of its own.
type scenario struct {
	t                                     *testing.T
	work, tree, name, latency, poll       string
	dir, repo, record, out, landURL, host string
	off, clusterType                      string
	rejectNodes, surprise                 bool
	refuseStore                           string
	poolDownloads                         atomic.Int32 // the plan check of the pool cluster comes first, the Node check second
	extra                                 map[string]string
	secrets                               map[string]string
	cmd, land                             *exec.Cmd
	landProxy                             *httptest.Server
	done                                  chan int
}

func (sc *scenario) prepare(t *testing.T) {
	sc.t = t
	sc.dir = filepath.Join(sc.work, sc.name)
	sc.repo = filepath.Join(sc.dir, "repo")
	if err := os.CopyFS(sc.repo, os.DirFS(sc.tree)); err != nil {
		t.Fatal(err)
	}
	sc.record = filepath.Join(sc.repo, hwRecordFile)
	sc.out = filepath.Join(sc.dir, "out")
	sc.land = exec.Command(filepath.Join(sc.work, "fakeapi"), "-secrets-file", filepath.Join(sc.dir, "land.env"), "-latency", sc.latency, "-workload-nodes")
	stdout, err := sc.land.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = sc.land.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sc.stopLand)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		t.Fatalf("the stand-in did not start: %v", err)
	}
	go drain(stdout)
	sc.landURL = strings.TrimSpace(line)
	sc.host = strings.TrimPrefix(sc.landURL, "http://")
	if sc.secrets, err = fakeSecrets(filepath.Join(sc.dir, "land.env")); err != nil {
		t.Fatal(err)
	}
	sc.withQuota(t)
}

func (sc *scenario) withQuota(t *testing.T) {
	t.Helper()
	upstream, err := url.Parse(sc.landURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) }}
	pool := func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, "-pool-walkthrough/kubeconfig") }
	proxy.ModifyResponse = func(r *http.Response) error {
		if r.StatusCode == http.StatusOK && pool(r.Request) {
			sc.poolDownloads.Add(1)
		}
		if sc.surprise {
			return addUnknownField(r)
		}
		return nil
	}
	sc.landProxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/regions/global/organizations/org-demo/projects/demo/quota":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"dimensions":[{"dimension":"node_count","unit":"count","enforced":true,"overLimit":false,"limit":12,"used":0,"headroom":12,"bindingScope":"tenant","scopes":[{"scope":"tenant","targetId":"org-demo","limit":12,"used":0,"headroom":12,"overLimit":false}]}]}`)
		case r.Method == sc.refuseStore && strings.Contains(r.URL.Path, "/storage/file-stores"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":{"code":400,"message":"fixture refused the file store"}}`)
		case sc.rejectNodes && pool(r) && sc.poolDownloads.Load() > 0:
			http.Error(w, "Forbidden: do not leak this credential", http.StatusForbidden)
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	sc.landURL, sc.host = sc.landProxy.URL, strings.TrimPrefix(sc.landProxy.URL, "http://")
}

func (sc *scenario) start(t *testing.T) *scenario {
	sc.prepare(t)
	sc.run(t)
	return sc
}

// run starts the check against the stand-in, in a process group of its own.
func (sc *scenario) run(t *testing.T) {
	out, err := os.Create(sc.out)
	if err != nil {
		t.Fatal(err)
	}
	sc.cmd = exec.Command(filepath.Join(sc.work, "realapi"), "hardware")
	sc.cmd.Dir, sc.cmd.Stdout, sc.cmd.Stderr = sc.repo, out, out
	sc.cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	tfdata := filepath.Join(sc.dir, "tfdata")
	if err := os.Mkdir(tfdata, 0o700); err != nil {
		t.Fatal(err)
	}
	values := map[string]string{"TF_DATA_DIR": tfdata, envVar("ENDPOINT"): sc.landURL, "REAL_API_CONFIRM": sc.host, "REAL_API_HARDWARE_TEST_LOOPBACK": "1",
		envVar("REGION"): "us-texas-1", envVar("PROJECT"): "demo", envVar("CLIENT_ID"): sc.secrets["FAKE_CLIENT_ID"],
		envVar("CLIENT_SECRET"): sc.secrets["FAKE_CLIENT_SECRET"], envVar("POLL_INTERVAL"): sc.poll, "REAL_API_CLUSTER_TYPE": cmp.Or(sc.clusterType, fakePoolMetadataType),
		"REAL_API_VERSION": "v1.3.0-rc.5", "REAL_API_LANDSCAPE": "stand-in", "REAL_API_HEARTBEAT": "5", "REAL_API_MINT_PACE": "0", "REAL_API_NODE_WAIT": "60",
		"REAL_API_BUILD_OFF": sc.off, "REAL_API_ORGANIZATION_ID": "org-demo"}
	maps.Copy(values, sc.extra)
	sc.cmd.Env = env(values, envVar("API_KEY"), "REAL_API_KUBE_CONTEXT", "REAL_API_ADDRESS_POOL", "REAL_API_KEEP")
	if err := sc.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc.done = make(chan int, 1)
	go func() {
		err := sc.cmd.Wait()
		sc.done <- exitCode(err)
		if cerr := out.Close(); cerr != nil {
			t.Error(cerr)
		}
	}()
	// Everything the run started goes when the test does, Terraform
	// included, which runs in a group of its own.
	t.Cleanup(func() {
		for _, pid := range append(below(sc.cmd.Process.Pid), sc.cmd.Process.Pid) {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Error(err)
			}
		}
	})
}

// wait is the run's exit status, after ten minutes at most.
func (sc *scenario) wait() int {
	select {
	case code := <-sc.done:
		sc.done <- code
		return code
	case <-time.After(10 * time.Minute):
		sc.t.Fatalf("the run was still going after ten minutes:\n%s", sc.output())
	}
	return -1
}

func (sc *scenario) output() string {
	b := []byte(readText(sc.out))
	return string(b)
}

func (sc *scenario) runDir() string {
	m := regexp.MustCompile(`results in (.*)/results\.txt`).FindStringSubmatch(sc.output())
	if m == nil {
		sc.t.Fatalf("the run never named its directory:\n%s", sc.output())
	}
	return m[1]
}

func (sc *scenario) read(side, log string) string {
	b := []byte(readText(filepath.Join(sc.runDir(), side, log)))
	return string(b)
}

// waitFor waits until text is in file, for five minutes at most, or fails
// when the run exits first without printing it.
func (sc *scenario) waitFor(file, text string) {
	sc.t.Helper()
	if testwait.Within(sc.t.Context(), 5*time.Minute, 200*time.Millisecond, func(context.Context) bool {
		if b := []byte(readText(file)); bytes.Contains(b, []byte(text)) {
			return true
		}
		select {
		case code := <-sc.done:
			sc.done <- code
			if b := []byte(readText(file)); bytes.Contains(b, []byte(text)) {
				return true
			}
			sc.t.Fatalf("the run exited %d before %s said %q:\n%s", code, file, text, sc.output())
		default:
		}
		return false
	}) {
		return
	}
	sc.t.Fatalf("%s never said %q:\n%s", file, text, sc.output())
}

// midCreate waits until the landscape side's apply has created its first
// resource, the instance group. The network and security group take one more
// poll, and the subnets and the cluster start after them, so a stop then
// lands with something in state and creates in flight.
func (sc *scenario) midCreate() {
	sc.waitFor(sc.out, "real/full-everything-apply started")
	sc.waitFor(filepath.Join(sc.runDir(), "real", "full-everything-apply.log"), "Creation complete")
}

func (sc *scenario) has(file, pattern string) {
	sc.t.Helper()
	b := []byte(readText(file))
	if !regexp.MustCompile(`(?m)^` + pattern).Match(b) {
		sc.t.Errorf("%s has no line starting %q:\n%s", file, pattern, b)
	}
}

func (sc *scenario) says(patterns ...string) {
	sc.t.Helper()
	for _, p := range patterns {
		if !regexp.MustCompile(p).MatchString(sc.output()) {
			sc.t.Errorf("the run never said %q:\n%s", p, sc.output())
		}
	}
}

func (sc *scenario) passed(steps ...string) {
	sc.t.Helper()
	for _, s := range steps {
		sc.has(filepath.Join(sc.runDir(), "results.txt"), `PASS +`+regexp.QuoteMeta(s)+`( |$)`)
	}
}

func (sc *scenario) unlocked() {
	sc.t.Helper()
	path := filepath.Join(sc.repo, realAPIDir, "hardware", sc.host+".lock")
	file, err := openHardwareLock(path, sc.host)
	if err != nil {
		sc.t.Fatalf("could not take the hardware lock after the run: %v", err)
	}
	if err := file.Close(); err != nil {
		sc.t.Fatal(err)
	}
}

// cleanedUp: the cleanup passed and left nothing in state.
func (sc *scenario) cleanedUp() {
	sc.t.Helper()
	sc.has(filepath.Join(sc.runDir(), "results.txt"), "PASS  cleanup real/full-everything")
	if strings.Contains(sc.output(), " still holds, on ") {
		sc.t.Errorf("the cleanup passed, and state still holds something:\n%s", sc.output())
	}
}

func (sc *scenario) mintToken() (string, error) {
	sc.t.Helper()
	status, body, err := call("", http.MethodPost, sc.landURL+"/v1/regions/global/auth/token",
		map[string]string{"grant_type": "client_credentials", "client_id": sc.secrets["FAKE_CLIENT_ID"], "client_secret": sc.secrets["FAKE_CLIENT_SECRET"]})
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err != nil || status != 200 || json.Unmarshal(body, &tok) != nil {
		return "", fmt.Errorf("no token from the stand-in: HTTP %d: %w", status, err)
	}
	return tok.AccessToken, nil
}

// objects is every object the stand-in holds for the run, by kind.
func (sc *scenario) objects() (map[string][]map[string]any, error) {
	sc.t.Helper()
	token, err := sc.mintToken()
	if err != nil {
		return nil, err
	}
	id := filepath.Base(sc.runDir())
	out := map[string][]map[string]any{}
	for _, k := range []string{"compute/clusters:clusters", "compute/instance-groups:instanceGroups", "storage/file-stores:fileStores",
		"networking/networks:networks", "networking/security-groups:securityGroups"} {
		path, key, _ := strings.Cut(k, ":")
		status, body, err := call(token, http.MethodGet, sc.landURL+"/v1/regions/us-texas-1/projects/demo/"+path+"?limit=100", nil)
		if err != nil {
			return nil, fmt.Errorf("listing %s on the stand-in: %w", path, err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("listing %s on the stand-in answered HTTP %d", path, status)
		}
		found, err := rows(body, key)
		if err != nil {
			return nil, fmt.Errorf("listing %s on the stand-in: %w", path, err)
		}
		_, kind, _ := strings.Cut(path, "/")
		for _, o := range found {
			if strings.HasPrefix(field(o, "id"), id) {
				out[kind] = append(out[kind], o)
			}
		}
	}
	return out, nil
}

func TestHardwareInventoryRejectsErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, wantError string
		status                int
	}{
		{"HTTP error", `{"error":{"code":403,"message":"forbidden"}}`, "HTTP 403", http.StatusForbidden},
		{"missing list", `{}`, "clusters", http.StatusOK},
		{"malformed list", `{"clusters":{}}`, "clusters", http.StatusOK},
		{"documented empty lists", "", "", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keys := map[string]string{"clusters": "clusters", "instance-groups": "instanceGroups", "file-stores": "fileStores",
				"networks": "networks", "security-groups": "securityGroups"}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.Method == http.MethodPost {
					if _, writeErr := w.Write([]byte(`{"access_token":"token"}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
					return
				}
				w.WriteHeader(tc.status)
				body := tc.body
				if body == "" {
					body = fmt.Sprintf("{%q:[]}", keys[filepath.Base(r.URL.Path)])
				}
				if _, writeErr := w.Write([]byte(body)); writeErr != nil {
					t.Errorf("writing test response: %v", writeErr)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			out := filepath.Join(dir, "output")
			write(t, out, "results in "+filepath.Join(dir, "run-1", "results.txt"))
			sc := &scenario{t: t, landURL: server.URL, out: out, secrets: map[string]string{
				"FAKE_CLIENT_ID": "id", "FAKE_CLIENT_SECRET": "secret",
			}}
			got, err := sc.objects()
			if tc.wantError == "" {
				if err != nil || len(got) != 0 {
					t.Errorf("empty inventory = %v, %v, want an empty map and no error", got, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("objects error = %v, want one containing %q", err, tc.wantError)
			}
		})
	}
}

func TestHardwareKeepsPartialRows(t *testing.T) {
	t.Parallel()
	keys := map[string]string{
		"instance-groups": "instanceGroups", "instances": "instances", "networks": "networks",
		"vpcs": "vpcs", "security-groups": "securityGroups", "file-stores": "fileStores",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch path := filepath.Base(r.URL.Path); path {
		case "token":
			fmt.Fprint(w, `{"access_token":"sample","token_type":"Bearer","expires_in":900}`)
		case "clusters":
			if r.URL.Query().Get("pageToken") == "page-2" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"clusters":[{"id":"run-leftover"}],"nextPageToken":"page-2"}`)
		default:
			fmt.Fprintf(w, "{%q:[],\"totalCount\":0}", keys[path])
		}
	}))
	t.Cleanup(server.Close)
	hw := hwRun{endpoint: server.URL, region: "test", project: "sample", id: "run-"}
	left, unread := hw.landscapeLeft()
	if !slices.Equal(left, []string{"clusters run-leftover"}) || !slices.Equal(unread, []string{"could not list compute/clusters"}) {
		t.Fatalf("leftovers = %v, unread = %v, want the first-page cluster and its collection warning", left, unread)
	}
}

func TestListAllAllowsOptionalEmptyEnvelopes(t *testing.T) {
	answer := func(body string) func(context.Context, int) (*http.Response, error) {
		calls := 0
		return func(context.Context, int) (*http.Response, error) {
			calls++
			if calls != 1 {
				t.Fatalf("empty envelope caused %d reads, want 1", calls)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	for _, key := range []string{"organizations", "projects", "fileStores"} {
		got, err := listAll(context.Background(), key, answer(`{}`))
		if err != nil || len(got) != 0 {
			t.Errorf("%s empty envelope = %v, %v, want no rows or error", key, got, err)
		}
	}
	for _, body := range []string{`{"organizations":null}`, `{"nextPageToken":"more"}`, `{"totalCount":1}`} {
		if _, err := listAll(context.Background(), "organizations", answer(body)); err == nil {
			t.Errorf("organizations accepted %s", body)
		}
	}
}

func (sc *scenario) leftNothing() {
	sc.t.Helper()
	left, err := sc.objects()
	if err != nil {
		sc.t.Fatal(err)
	}
	if len(left) > 0 {
		sc.t.Errorf("a run that passed left %v", left)
	}
}

// saysWhatIsLeft: the summary names every object the stand-in still holds
// for the run, and says nothing is left only when that's so. A create a stop
// interrupts with its request in flight leaves an object no state holds when
// its id is set in configuration, so a stopped run may leave one.
func (sc *scenario) saysWhatIsLeft() {
	sc.t.Helper()
	left, err := sc.objects()
	if err != nil {
		sc.t.Fatal(err)
	}
	if len(left) == 0 {
		sc.says("nothing left on " + sc.host + " from this run")
		return
	}
	sc.says("the landscape still has, named for this run:")
	for kind, objs := range left {
		for _, o := range objs {
			sc.says(`(?m)^ *` + regexp.QuoteMeta(kind+" "+field(o, "id")) + `$`)
		}
	}
}

// namesWhatItIs: everything the stand-in holds for the run says in its
// display name and description that a Terraform provider automated test
// made it, safe to delete if left over.
func (sc *scenario) namesWhatItIs() {
	sc.t.Helper()
	objects, err := sc.objects()
	if err != nil {
		sc.t.Fatal(err)
	}
	for kind, objs := range objects {
		for _, o := range objs {
			if !strings.Contains(field(o, "displayName"), "Terraform provider automated test") || !strings.Contains(field(o, "description"), "safe to delete if left over") {
				sc.t.Errorf("%s %s does not say what it is: %v", kind, field(o, "id"), o)
			}
		}
	}
}

// stopLand closes the endpoint Terraform uses and stops the fake behind it.
func (sc *scenario) stopLand() {
	if sc.landProxy != nil {
		sc.landProxy.CloseClientConnections()
		sc.landProxy.Close()
		sc.landProxy = nil
	}
	if sc.land != nil {
		stopProcess(sc.land)
		sc.land = nil
	}
}

func containsAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}
	return true
}

// copyTree copies this tree as it is, committed or not, into dir, and makes
// the copy a repository, so a run's record and .real-api/ land there.
func copyTree(t *testing.T, dir string) string {
	t.Helper()
	lsFiles := exec.Command("git", "-C", "../..", "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	lsFiles.Env = testutil.GitEnv()
	out, err := lsFiles.Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if f == hwRecordFile {
			continue
		}
		b, err := os.ReadFile(filepath.Join("../..", f))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		st, err := os.Stat(filepath.Join("../..", f))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dir, f), string(b))
		if err := os.Chmod(filepath.Join(dir, f), st.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	gitIn(t, dir, "init", "-q")
	gitIn(t, dir, "add", "-A")
	return dir
}

// below is every process under pid. Terraform runs in a process group of its
// own, so a group's kill misses it.
func below(pid int) []int {
	var all []int
	out, err := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	if err != nil {
		// pgrep exits 1 when nothing matches.
		return all
	}
	for _, f := range strings.Fields(string(out)) {
		if c, err := strconv.Atoi(f); err == nil {
			all = append(append(all, below(c)...), c)
		}
	}
	return all
}

func TestHardwareCleanupRetriesOnlyTransientConflict(t *testing.T) {
	t.Setenv("REAL_API_KEEP", "")
	for _, tc := range []struct {
		name, detail string
		attempts     int
		pass         bool
	}{
		{"settling", "The platform answered 409 Conflict.\n\nQuota is settling, retry shortly.", 2, true},
		{"permanent", "The platform answered 409 Conflict.\n\nStill in use.", 1, false},
		{"other", "The platform answered 403 Forbidden.\n\nretry shortly", 1, false},
		{"mixed", "The platform answered 409 Conflict.\n\nretry shortly\nError: unrelated failure", 1, false},
		{"leftovers", "", 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			o := newOutput(io.Discard, io.Discard)
			r := &tfRun{o: o, results: filepath.Join(dir, "results")}
			hw := &hwRun{o: o, dir: dir, r: r}
			d := hw.sides()[0]
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "terraform.tfstate"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			script := fmt.Sprintf(`#!/bin/sh
if test "$1" = state; then echo k0rdent_network.example; exit 0; fi
echo destroy >> calls
if test -z '%[1]s'; then exit 0; fi
if test ! -f failed; then
 touch failed
 echo 'Error: Could not delete network
%[1]s' >&2
 exit 1
fi
rm terraform.tfstate
`, tc.detail)
			bin := filepath.Join(dir, "terraform")
			if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			r.bin = testTerraformCLI(t, bin)
			hw.cleanup(t.Context())
			result := readText(r.results)
			if got := strings.Count(readText(filepath.Join(d, "calls")), "destroy"); got != tc.attempts || strings.Contains(result, "PASS") != tc.pass || strings.Contains(result, "FAIL") == tc.pass {
				t.Fatalf("destroy attempts %d: %s", got, result)
			}
		})
	}
}
