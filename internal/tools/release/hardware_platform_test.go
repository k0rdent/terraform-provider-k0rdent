package main

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	return &hardwareReleaseDriver{do: e, directory: bin, cliDir: bin, report: new(bytes.Buffer)}
}

func TestHardwareRestAllowsZeroShareTypes(t *testing.T) {
	d := hardwarePlatformDriver(t, 3, 0)
	storage := releaseStep{hardwareTerraform, stepStorage}
	row, err := performHardwareStep(t.Context(), storage, d.run)
	if !errors.Is(err, errHardwareStorageUnavailable) || !qualifiesForHardwareWait(row) {
		t.Errorf("storage should still wait for share types: %+v, %v", row, err)
	}
	rest := releaseStep{hardwareTerraform, stepRest}
	if err := d.run(t.Context(), rest); err != nil {
		t.Fatalf("rest should run with zero share types: %v", err)
	}
	if calls := strings.Fields(string(readFile(t, d.do["CALLS"]))); len(calls) != 1 || calls[0] != "real-api-check-hardware" {
		t.Fatalf("called make targets %v, want only the hardware walkthrough", calls)
	}
}

func TestHardwareReleaseWithNoNodeQuota(t *testing.T) {
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", "v1.4.0-dev.10")
	quotaAPI := hardwareQuotaViewHTTP(t, hardwareEmptyQuotaView)
	d := hardwarePlatformDriverWithCatalogs(t, quotaAPI, 0, `{"shareTypes":[{"state":"active"}],"totalCount":1}`)
	d.do[hardwareNodeBudget] = "3"
	report := new(bytes.Buffer)
	d.report = report

	// Record the Make arguments and simulate the acceptance output the driver checks.
	var stub strings.Builder
	stub.WriteString("#!/bin/sh\nprintf '%s\\n' \"$@\" >> \"$CALLS\"\ncat <<'RESULTS'\n")
	passingCases := append(hardwarePipelineCases(stepPipeline),
		"TestAccCluster_AbsoluteClusterTypeCreates/cluster", testmatrix.PipelineUpgradeTest+"/walkthrough/cluster")
	for _, name := range passingCases {
		fmt.Fprintf(&stub, "--- PASS: %s (0.1s)\n", name)
	}
	stub.WriteString("RESULTS\n")
	if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub.String()), 0o700); err != nil {
		t.Fatal(err)
	}

	steps := fixtureHardwareSteps()
	passed := 0
	if err := runHardwareRelease(t.Context(), steps, nil, "", d.run, func(row releaseProofRow, err error) error {
		if row.Status != proofPassed || err != nil {
			return fmt.Errorf("%s: status %s, step error %v", stageName(row.releaseStep), row.Status, err)
		}
		passed++
		t.Logf("%s admitted", stageName(row.releaseStep))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if passed != len(steps) {
		t.Fatalf("%d steps passed, want %d", passed, len(steps))
	}
	const scaleSelector = `RUN=^TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero\z`
	if calls := string(readFile(t, d.do["CALLS"])); !strings.Contains(calls, scaleSelector+"\n") {
		t.Fatalf("Make did not receive the scale selector %q", scaleSelector)
	}
	t.Log(scaleSelector)
	const budgetReport = "Project sets no node quota. Release budget: 3 nodes from REAL_API_NODE_BUDGET. Checked 1 capacity pool(s)."
	if strings.Count(report.String(), budgetReport+"\n") != len(steps)-1 {
		t.Fatalf("expected the budget source for each capacity check, got:\n%s", report)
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
		{name: "cap lowers quota", quota: 4, minimum: 1, cap: "3", pools: "bmaas/gpu=4", refusal: "need 4 nodes, above the 3-node release budget"},
		{name: "cap cannot raise quota", quota: 3, minimum: 1, cap: "4", pools: "bmaas/gpu=4", refusal: "need 4 nodes, above the 3-node release budget"},
		{name: "capacity pools can exceed the need", quota: 3, pools: "bmaas/gpu=4"},
		{name: "capacity pools must cover the step", quota: 4, minimum: 1, pools: "bmaas/gpu=3", refusal: "require 3 nodes; rest needs 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, tc.quota, tc.minimum)
			d.do["REAL_API_CAPACITY_POOLS"] = tc.pools
			d.do["REAL_API_NODE_BUDGET"] = tc.cap
			preflight := releaseStep{hardwareTerraform, stepPreflight}
			preflightErr := d.run(t.Context(), preflight)
			if tc.refusal == "" && preflightErr != nil {
				t.Fatalf("preflight: %v", preflightErr)
			}
			if tc.refusal != "" && (!errors.Is(preflightErr, errHardwareCapacityInsufficient) || !strings.Contains(preflightErr.Error(), tc.refusal)) {
				t.Fatalf("preflight = %v, want a capacity refusal containing %q", preflightErr, tc.refusal)
			}
			rest := releaseStep{hardwareTerraform, stepRest}
			row, err := performHardwareStep(t.Context(), rest, d.run)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("rest: %v", err)
				}
				t.Logf("preflight passed; rest allowed\n%s", d.report)
			} else {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) || !qualifiesForHardwareWait(row) {
					t.Fatalf("rest = %+v, %v, want a hardware wait containing %q", row, err, tc.refusal)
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
		{name: "cap", quota: 4, cap: "1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := hardwarePlatformDriver(t, tc.quota, 0)
			d.do["REAL_API_NODE_BUDGET"] = tc.cap
			err := d.run(t.Context(), releaseStep{hardwareTerraform, stepPreflight})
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
			passLine := "--- PASS: TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero (0.1s)"
			stub := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$CALLS\"\nprintf '%s\\n' '" + passLine + "'\n"
			if err := os.WriteFile(filepath.Join(d.directory, "make"), []byte(stub), 0o700); err != nil {
				t.Fatal(err)
			}
			step := releaseStep{hardwareTerraform, stepPipelineScale}
			row, err := performHardwareStep(t.Context(), step, d.run)
			if tc.minimum == 0 {
				if err != nil {
					t.Fatalf("scale from zero: %v", err)
				}
				if got := string(readFile(t, d.do["CALLS"])); !strings.Contains(got, "RUN=^TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero\\z\n") {
					t.Fatalf("scale from zero used the wrong selector: %s", got)
				}
				t.Log("pipeline-scale allowed and selected TestAccPipeline_ScalesAnEmptyPoolUpAndBackToZero")
				return
			}
			if err == nil || !strings.Contains(err.Error(), "worker pool workers has minimum 1") ||
				!strings.Contains(err.Error(), "scaling up from zero needs minimum 0") {
				t.Fatalf("pipeline-scale returned %v, want the platform minimum refusal before make", err)
			}
			if hardwareTier(step) != 1 || row.WaitingForHardware || row.Status != proofFailed {
				t.Fatalf("pipeline-scale must fail Tier 1: %+v", row)
			}
			if _, statErr := os.Stat(d.do["CALLS"]); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("pipeline-scale started make: %v", statErr)
			}
			t.Logf("%v (tier 1; make not started)", err)
		})
	}
}
