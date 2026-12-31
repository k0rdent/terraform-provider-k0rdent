package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

const platformClusterType = "terraform-small-gb300"

// Production's paged storage catalog on 2026-12-16 returned {"shareTypes":[],"totalCount":0,"offset":0,"limit":100}.
const platformEmptyShareTypePage = `{"shareTypes":[],"totalCount":0,"offset":0,"limit":100}`

func hardwarePlatformDriver(t *testing.T, quota, workerMinimum int) *hardwareReleaseDriver {
	t.Helper()
	return hardwarePlatformDriverWithCatalogs(t, hardwareQuotaHTTP(t, fmt.Sprint(quota)), workerMinimum, platformEmptyShareTypePage)
}

func hardwarePlatformDriverWithCatalogs(t *testing.T, quotaAPI http.Handler, workerMinimum int, shareTypePage string) *hardwareReleaseDriver {
	t.Helper()
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/regions/region-a/compute/cluster-types/" + platformClusterType:
			_, _ = fmt.Fprintf(w, `{"id":%q,"version":5,"status":"available","nodePools":[
				{"id":"control-plane","role":"control-plane","nodeCountMin":1,"nodeCountMax":3,"nodeCountDefault":1,"machineType":"/v1/regions/global/infrastructure/machine-types/gpu"},
				{"id":"workers","role":"worker","nodeCountMin":%d,"nodeCountMax":32,"nodeCountDefault":1,"machineType":"/v1/regions/global/infrastructure/machine-types/gpu"}]}`, platformClusterType, workerMinimum)
		case "GET /v1/regions/region-a/projects/other/compute/clusters":
			if r.URL.Query().Get("limit") != "1" {
				t.Errorf("expected a one-row second-project read, got %s", r.URL)
			}
			_, _ = fmt.Fprint(w, `{"clusters":[]}`)
		case "GET /v1/regions/region-a/storage/share-types":
			if query := r.URL.Query(); query.Get("includeTotal") != "true" || query.Get("limit") == "" || query.Get("offset") != "0" {
				http.Error(w, "expected the first counted share-type page", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprint(w, shareTypePage)
		default:
			quotaAPI.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(api.Close)
	prom := httptest.NewServer(hardwareCapacityHTTP(t, []int{4}, 0, ""))
	t.Cleanup(prom.Close)
	bin := t.TempDir()
	makeStub := "#!/bin/sh\nprintf '%s\\n' \"$2\" >> \"$CALLS\"\n"
	makeStub += "cat <<'REST'\n" + restPassLog + "REST\n"
	if err := os.WriteFile(filepath.Join(bin, "make"), []byte(makeStub), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := hardwarePreflightEnv(api.URL, prom.URL)
	e["PATH"] = os.Getenv("PATH")
	e["REAL_API_CLUSTER_TYPE"] = platformClusterType
	e["ACC_REAL_CLUSTER_TYPE"] = platformClusterType
	e["ACC_REAL_WORKER_POOL"] = "workers"
	e["CALLS"] = filepath.Join(bin, "calls")
	return &hardwareReleaseDriver{do: e, directory: bin, cliDir: bin, report: &lockedWriter{w: new(bytes.Buffer)},
		progress: hardwareProgress{Receipt: releaseReceipt{CapacitySource: fixtureCapacitySource}}}
}

func TestHardwareRestAllowsZeroShareTypes(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	storage := releaseStep{hardwareTerraform, stepStorage}
	row, err := runHardwareStep(t.Context(), d, storage)
	if !errors.Is(err, errHardwareStorageUnavailable) || !qualifiesForHardwareWait(row) {
		t.Errorf("storage should still wait for share types: %+v, %v", row, err)
	}
	rest := releaseStep{hardwareTerraform, stepRest}
	if _, err := runHardwareStep(t.Context(), d, rest); err != nil {
		t.Fatalf("rest should run with zero share types: %v", err)
	}
	if calls := strings.Fields(string(readFile(t, d.do["CALLS"]))); len(calls) != 1 || calls[0] != "real-api-check-hardware" {
		t.Fatalf("called make targets %v, want only the hardware walkthrough", calls)
	}
}

// TestARunNeedsAQuotaThatCapsIt checks that no case starts unless the platform
// enforces the run's server cap.
func TestARunNeedsAQuotaThatCapsIt(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	for name, tc := range map[string]struct{ view, cap, says string }{
		"none":            {hardwareEmptyQuotaView, "3", "nor its organization has an enforced node quota"},
		"above the cap":   {projectQuotaView(4, 0), "3", "is 4, above REAL_API_NODE_BUDGET=3"},
		"above a low cap": {projectQuotaView(3, 0), "2", "is 3, above REAL_API_NODE_BUDGET=2"},
	} {
		t.Run(name, func(t *testing.T) {
			d := hardwarePlatformDriverWithCatalogs(t, hardwareQuotaViewHTTP(t, tc.view), 0, platformEmptyShareTypePage)
			d.do[hardwareNodeBudget], d.do[pipelineScopeProject] = tc.cap, "other"
			if err := d.prepare(t.Context(), nil); !errors.Is(err, errQuotaCap) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the run was prepared with %v, want a refusal that says %q", err, tc.says)
			}
			_, err := runHardwareStep(t.Context(), d, releaseStep{hardwareTerraform, stepPreflight})
			if !errors.Is(err, errQuotaCap) || !strings.Contains(err.Error(), tc.says) {
				t.Errorf("the preflight returned %v, want a refusal that says %q", err, tc.says)
			}
			if _, err := os.Stat(d.do["CALLS"]); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the preflight started make: %v", err)
			}
		})
	}
}

// The quota can be checked before a run without creating or writing anything. The
// platform stub fails the test on any other request.
func TestTheQuotaCanBeCheckedAlone(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	for name, tc := range map[string]struct {
		view, says string
		code       int
	}{
		"capped":              {projectQuotaView(3, 1), "no more than 3 servers, and REAL_API_NODE_BUDGET is 3. The quota that binds is the project's: it counts 1 of 3. The project lists 0 clusters. Nothing was created.", 0},
		"by its organization": {organizationQuotaView(3, 3), "The quota that binds is the organization's: it counts 3 of 3.", 0},
		"by both":             {bothQuotasView(8, 7, 3, 1), "at no more than 3 servers, and REAL_API_NODE_BUDGET is 3. The quota that binds is the organization's: it counts 7 of 8.", 0},
		"above the cap":       {projectQuotaView(8, 0), "is 8, above REAL_API_NODE_BUDGET=3", 1},
		"none":                {hardwareEmptyQuotaView, "nor its organization has an enforced node quota", 1},
	} {
		t.Run(name, func(t *testing.T) {
			d := hardwarePlatformDriverWithCatalogs(t, hardwareQuotaViewHTTP(t, tc.view), 0, platformEmptyShareTypePage)
			d.do[hardwareNodeBudget] = "3"
			dir := t.TempDir()
			t.Chdir(dir)
			var out bytes.Buffer
			if code := run([]string{"hardware-quota"}, d.do, &out, &out); code != tc.code || !strings.Contains(out.String(), tc.says) {
				t.Errorf("exit %d with %q, want %d and %q", code, out.String(), tc.code, tc.says)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Errorf("it wrote %v, %v", files, err)
			}
		})
	}
}

func TestHardwareReleaseWithItsNodeQuota(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0-dev.10")
	quotaAPI := hardwareQuotaViewHTTP(t, projectQuotaView(3, 0))
	d := hardwarePlatformDriverWithCatalogs(t, quotaAPI, 0, `{"shareTypes":[{"state":"active"}],"totalCount":1}`)
	d.do[hardwareNodeBudget] = "3"
	report := new(bytes.Buffer)
	d.report = &lockedWriter{w: report}

	// Record the Make arguments and simulate the acceptance output the driver checks.
	var stub strings.Builder
	stub.WriteString("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$CALLS\"\ncat <<'RESULTS'\n")
	passingCases := append(hardwarePipelineCases(),
		"TestAccCluster_AbsoluteClusterTypeCreates/cluster", testmatrix.PipelineSharedClusterTest)
	for _, name := range passingCases {
		fmt.Fprintf(&stub, "--- PASS: %s (0.1s)\n", name)
	}
	stub.WriteString(restPassLog + upgradePassLog() + "RESULTS\n")
	if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub.String()), 0o700); err != nil {
		t.Fatal(err)
	}

	d.steps = fixtureHardwareSteps()
	run := hardwareRun{runner: d, journal: d.record, report: d.report, ledger: &d.ledger}
	if err := run.schedule(t.Context(), d.steps, ""); err != nil {
		t.Fatal(err)
	}
	if err := verifyHardwareReceipt(d.progress.Receipt, d.steps, "", "", false); err != nil {
		t.Fatalf("the finished run's receipt was refused: %v", err)
	}
	const scaleSelector = `RUN=^TestAccPipeline_NewReleaseCluster\z`
	if calls := string(readFile(t, d.do["CALLS"])); !strings.Contains(calls, scaleSelector+"\n") {
		t.Fatalf("Make did not receive the scale selector %q", scaleSelector)
	}
	t.Log(scaleSelector)
	const budgetReport = "Quota headroom: 3 nodes, by the project's quota. Release budget: 3 nodes. Checked 1 capacity pool(s)."
	if !strings.Contains(report.String(), budgetReport+"\n") {
		t.Fatalf("expected the budget source for a capacity check, got:\n%s", report)
	}
	t.Log(budgetReport)
}

func TestHardwareRestFitsLiveBudget(t *testing.T) {
	for _, tc := range []struct {
		name, cap, pools, refusal string
		quota, minimum            int
	}{
		{name: "three with empty workers", quota: 3, pools: "bmaas/gpu=3"},
		{name: "four with required workers", quota: 4, minimum: 1, pools: "bmaas/gpu=4"},
		{name: "three with required workers", quota: 3, minimum: 1, pools: "bmaas/gpu=3", refusal: "need 4 nodes, above the 3-node release budget"},
		{name: "cap cannot raise quota", quota: 3, minimum: 1, cap: "4", pools: "bmaas/gpu=4", refusal: "need 4 nodes, above the 3-node release budget"},
		{name: "capacity pools can exceed the need", quota: 3, pools: "bmaas/gpu=4"},
		{name: "capacity pools must cover the step", quota: 4, minimum: 1, pools: "bmaas/gpu=3", refusal: "require 3 nodes; rest needs 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, tc.quota, tc.minimum)
			d.do["REAL_API_CAPACITY_POOLS"] = tc.pools
			d.do["REAL_API_NODE_BUDGET"] = tc.cap
			preflight := releaseStep{hardwareTerraform, stepPreflight}
			_, preflightErr := runHardwareStep(t.Context(), d, preflight)
			if tc.refusal == "" && preflightErr != nil {
				t.Fatalf("preflight: %v", preflightErr)
			}
			if tc.refusal != "" && (!errors.Is(preflightErr, errHardwareCapacityInsufficient) || !strings.Contains(preflightErr.Error(), tc.refusal)) {
				t.Fatalf("preflight = %v, want a capacity refusal containing %q", preflightErr, tc.refusal)
			}
			rest := releaseStep{hardwareTerraform, stepRest}
			row, err := runHardwareStep(t.Context(), d, rest)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("rest: %v", err)
				}
				t.Log("preflight passed; rest allowed")
			} else {
				if err == nil || !strings.Contains(err.Error(), "need 4 nodes") && !strings.Contains(err.Error(), tc.refusal) || !qualifiesForHardwareWait(row) {
					t.Fatalf("rest = %+v, %v, want a hardware wait for 4 nodes", row, err)
				}
				t.Logf("preflight refused before make: %v", preflightErr)
			}
			checkRestMakeCalls(t, d.do["CALLS"], tc.refusal)

		})
	}
}

func checkRestMakeCalls(t *testing.T, path, refusal string) {
	t.Helper()
	if refusal != "" {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("make ran despite the capacity refusal: %v", err)
		}
		return
	}
	if calls := string(readFile(t, path)); calls != "live-preflight\nreal-api-check-hardware\n" {
		t.Fatalf("called make targets %q", calls)
	}
}

func TestHardwarePreflightRefusesBelowBudgetFloor(t *testing.T) {
	for _, tc := range []struct {
		name, cap string
		quota     int
	}{
		{name: "quota", quota: 1},
		{name: "quota at a low cap", quota: 1, cap: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, tc.quota, 0)
			d.do["REAL_API_NODE_BUDGET"] = tc.cap
			_, err := runHardwareStep(t.Context(), d, releaseStep{hardwareTerraform, stepPreflight})
			if !errors.Is(err, errHardwareCapacityInsufficient) || !strings.Contains(err.Error(), "1-node release budget, need at least 2") {
				t.Fatalf("preflight error = %v, want budget below two", err)
			}
			if _, err := os.Stat(d.do["CALLS"]); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("preflight started make: %v", err)
			}
		})
	}
}

func TestHardwareScaleChecksWorkerMinimumBeforeMake(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0-dev.10")
	for _, tc := range []struct {
		name           string
		quota, minimum int
	}{
		{name: "quota 3 minimum 0", quota: 3},
		{name: "quota 4 minimum 1", quota: 4, minimum: 1},
		{name: "quota 3 minimum 1", quota: 3, minimum: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, tc.quota, tc.minimum)
			stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CALLS\"\ncat <<'END'\n"
			for _, name := range requiredPipelineChecks(testmatrix.PipelineNewClusterTest, d.do) {
				stub += "--- PASS: " + name + " (0.1s)\n"
			}
			stub += "END\n"
			if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			step := releaseStep{hardwareTerraform, stepPipelineShared}
			row, err := runHardwareStep(t.Context(), d, step)
			if tc.minimum == 0 {
				if err != nil {
					t.Fatalf("scale from zero: %v", err)
				}
				if got := string(readFile(t, d.do["CALLS"])); !strings.Contains(got, "RUN=^TestAccPipeline_NewReleaseCluster\\z\n") {
					t.Fatalf("scale from zero used the wrong selector: %s", got)
				}
				t.Log("pipeline-shared allowed and selected TestAccPipeline_NewReleaseCluster")
				return
			}
			if err == nil || !strings.Contains(err.Error(), "worker pool workers has minimum 1") ||
				!strings.Contains(err.Error(), "scaling up from zero needs minimum 0") {
				t.Fatalf("pipeline-shared returned %v, want the platform minimum refusal before make", err)
			}
			if hardwareTier(step) != 1 || row.WaitingForHardware || row.Status != proofFailed {
				t.Fatalf("pipeline-shared must fail Tier 1: %+v", row)
			}
			if _, statErr := os.Stat(d.do["CALLS"]); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("pipeline-shared started make: %v", statErr)
			}
			t.Logf("%v (tier 1; make not started)", err)
		})
	}
}

func fixtureGrowth(step string) string {
	if step == stepRest {
		return proofPassed
	}
	return ""
}

func fixtureShown(step string) string {
	if step == stepRest {
		return growthBeside
	}
	return ""
}

func fixtureCleared(step string) string {
	if step == stepRest {
		return taintStayedAway
	}
	return ""
}

// fixtureNote is the report of the `rest` step: the growth result, the
// comparison result, the run detail, the cleared taint, and the growth
// scenario. The other steps report nothing.
func fixtureNote(step string) string {
	if step != stepRest {
		return ""
	}
	return strings.Join([]string{proofPassed, proofPassed, "", taintStayedAway, growthBeside}, " ") + "\n" + proofPassed
}

const restPassLog = `PASS real/full-everything-pool-create-state
PASS real/full-everything-peering-connectivity
` + baselineCatalog + `PASS real/full-everything-pool-create-nodes
PASS real/full-everything-pool-update-apply
PASS real/full-everything-pool-update-replan
PASS real/full-everything-pool-update-state
PASS real/full-everything-pool-update-nodes
PASS real/full-everything-pool-cleared-taint
PASS real/full-everything-pool-grow-apply
PASS real/full-everything-pool-grow-replan
PASS real/full-everything-pool-grow-state
PASS real/full-everything-pool-grow-nodes
PASS real/full-everything-pool-grow-worker worker workers grew from 1 to 2 with control-plane at one
PASS real/full-everything-pool-node-local
` + upgradeCatalogLine + upgradeV1 + ` ` + upgradeV2 + `
PASS real/pool-metadata-version-upgrade ` + upgradeV1 + ` to ` + upgradeV2 + `, one accepted provider upgrade request, same cluster UID and 3 nodes, Ready Node, empty plan in 2s
PASS fake drift 46 operations compared
`

func TestGrowthIsRequiredEvenWithAnApprovedWait(t *testing.T) {
	step := fixtureStep(stepRest)
	sweep := fixtureStep(stepSweep)
	for _, tc := range []struct {
		missing string
		want    bool
	}{
		{"", true}, {"node-local", true}, {"grow-worker", false}, {"create-state", false},
		{"update-apply", false}, {"update-replan", false}, {"update-state", false}, {"update-nodes", false}, {"cleared-taint", false},
		{"grow-apply", false}, {"grow-replan", false}, {"grow-state", false}, {"grow-nodes", false},
	} {
		d := hardwarePlatformDriver(t, 3, 0)
		log := restPassLog
		if tc.missing != "" {
			log = regexp.MustCompile("(?m)^PASS "+restPoolPrefix+tc.missing+"( .*)?\n").ReplaceAllString(log, "")
		}
		evidenceMake(t, d, "#!/bin/sh\ncat <<'END'\n"+log+"END\n")
		row, err := runHardwareStep(t.Context(), d, step)
		if (err == nil) != (tc.missing == "") || err != nil && !qualifiesForHardwareWait(row) {
			t.Fatalf("without %q: %v, %+v", tc.missing, err, row)
		}
		receipt := releaseReceipt{CapacitySource: fixtureCapacitySource, Steps: []releaseProofRow{row, {releaseStep: sweep, Status: proofPassed}}}
		steps := []releaseStep{step, sweep}
		if err := verifyHardwareReceipt(receipt, steps, "", "", true); (err == nil) != tc.want {
			t.Errorf("without %q: %+v, verification returned %v", tc.missing, row, err)
		}
		receipt.Steps[0].PoolGrowth = ""
		if err := verifyHardwareReceipt(receipt, steps, "", "", true); err == nil {
			t.Error("accepted a receipt without a growth result")
		}
	}
}

func TestPreflightNeedsRoomForWorkerGrowth(t *testing.T) {
	d := hardwarePlatformDriver(t, 2, 0)
	_, err := runHardwareStep(t.Context(), d, fixtureStep(stepPreflight))
	if !errors.Is(err, errHardwareCapacityInsufficient) || !strings.Contains(err.Error(), "rest worker growth can need 3 nodes") {
		t.Fatalf("preflight error = %v", err)
	}
	if _, err := os.Stat(d.do["CALLS"]); !os.IsNotExist(err) {
		t.Fatalf("started Make without room for growth: %v", err)
	}
}
