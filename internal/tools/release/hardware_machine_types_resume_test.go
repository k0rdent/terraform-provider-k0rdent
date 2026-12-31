package main

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestHardwareResumeChecksMachineTypesOnlyForPendingSteps(t *testing.T) {
	const retired = "retired-storage-type"
	quota := hardwareQuotaHTTP(t, "3")
	d := hardwarePlatformDriverWithCatalogs(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/cluster-types/"+retired):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/cluster-types/unpooled-storage-type"):
			_, _ = fmt.Fprint(w, `{"id":"unpooled-storage-type","status":"available","nodePools":[
				{"id":"control-plane","role":"control-plane","nodeCountMin":1,"nodeCountMax":1,"nodeCountDefault":1,"machineType":"/machine-types/cpu"},
				{"id":"workers","role":"worker","nodeCountMin":0,"nodeCountMax":2,"nodeCountDefault":1,"machineType":"/machine-types/gpu"}]}`)
		default:
			quota.ServeHTTP(w, r)
		}
	}), 0, platformEmptyShareTypePage)
	d.do[hardwareNodeBudget] = "3"
	d.do[pipelineScopeProject] = "other"
	d.do["TF_VAR_cluster_type_id"] = retired
	d.do["FROM"] = stepRest
	storage, rest := fixtureStep(stepStorage), fixtureStep(stepRest)
	d.steps = []releaseStep{storage, rest, fixtureStep(stepSweep)}
	version := strings.TrimSpace(string(readFile(t, "../../../ci/real-api/api-version")))
	t.Setenv("REAL_API_KUBE_CONTEXT", "")
	t.Setenv("REAL_API_VERSION", version)
	t.Chdir("../../..")
	d.progress.Receipt = releaseReceipt{Version: treeReceiptVersion, Environment: proofHardware,
		Tree: strings.Repeat("a", 40), APIVersion: version}
	previous := d.progress
	previous.Receipt.Steps = []releaseProofRow{{releaseStep: storage, Status: proofPassed}}
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), previous); err != nil {
		t.Fatal(err)
	}

	if err := d.prepare(t.Context(), nil); err != nil {
		t.Errorf("FROM=rest checked the retired type of the passed storage step: %v", err)
	}
	previous.Receipt.Steps[0].Status = proofNotProven
	if err := writeHardwareJSON(filepath.Join(d.directory, hardwareProgressFile), previous); err != nil {
		t.Fatal(err)
	}
	if err := d.prepare(t.Context(), nil); err == nil || !strings.Contains(err.Error(), retired) {
		t.Errorf("FROM=rest with unproven storage returned %v, want a refusal for the type storage still needs", err)
	}
	d.do["FROM"] = stepStorage
	if err := d.prepare(t.Context(), nil); err == nil || !strings.Contains(err.Error(), retired) {
		t.Errorf("FROM=storage returned %v, want a refusal for the type it will use", err)
	}
	d.do["FROM"] = stepRest
	d.do["TF_VAR_cluster_type_id"] = "unpooled-storage-type"
	want := "creates cpu nodes from cluster type unpooled-storage-type"
	if err := d.prepare(t.Context(), nil); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("FROM=rest with unproven storage returned %v, want %q for storage's control-plane node", err, want)
	}
}
