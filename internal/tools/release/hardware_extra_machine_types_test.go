package main

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtraOnlyPreflightChecksPendingMachineTypes(t *testing.T) {
	const changedType = "pipeline-type"
	quota := hardwareQuotaHTTP(t, "3")
	d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cluster-types/"+changedType) {
			_, _ = fmt.Fprint(w, `{"id":"pipeline-type","status":"available","nodePools":[
				{"id":"control-plane","role":"control-plane","nodeCountDefault":1,"machineType":"/machine-types/cpu"},
				{"id":"workers","role":"worker","nodeCountMin":0,"nodeCountDefault":1,"machineType":"/machine-types/gpu"}]}`)
			return
		}
		quota.ServeHTTP(w, r)
	}), 0, platformEmptyShareTypePage)
	d.do[hardwareNodeBudget], d.do[pipelineScopeProject] = "3", "other"
	d.do[extraCLITests], d.do["ACC_REAL_CLUSTER_TYPE"] = "1", changedType
	extra := releaseStep{"tofu/1.13.11", pipelineTestPrefix + "AdoptBeforeDestroy"}
	d.steps, d.extra = []releaseStep{fixtureStep(stepPipelineCore), fixtureStep(stepSweep)}, []releaseStep{extra}
	version := strings.TrimSpace(string(readFile(t, "../../../ci/real-api/api-version")))
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", version)
	t.Chdir("../../..")
	receipt := releaseReceipt{Version: treeReceiptVersion, Environment: proofHardware,
		Tree: strings.Repeat("a", 40), APIVersion: version, CapacitySource: fixtureCapacitySource}
	for _, step := range d.steps {
		receipt.Steps = append(receipt.Steps, releaseProofRow{releaseStep: step, Status: proofPassed})
	}
	d.progress.Receipt = receipt
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), d.progress); err != nil {
		t.Fatal(err)
	}
	if err := writeReleaseReceipt(d.directory, receipt); err != nil {
		t.Fatal(err)
	}

	want := stageName(extra) + " creates cpu nodes from cluster type " + changedType + ", and REAL_API_CAPACITY_POOLS only has gpu"
	if err := d.prepare(t.Context(), nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("extra-only preflight returned %v, want %q", err, want)
	}

	receipt.Extra = []extraProofRow{{releaseStep: extra, Status: proofPassed}}
	if err := writeReleaseReceipt(d.directory, receipt); err != nil {
		t.Fatal(err)
	}
	if err := d.prepare(t.Context(), nil); err != nil {
		t.Errorf("extra-only preflight checked a passing extra again: %v", err)
	}
}
