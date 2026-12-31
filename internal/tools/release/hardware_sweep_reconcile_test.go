//go:build unix && !aix && !solaris

package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/realapi"
)

func TestHardwareSweepReconcileOneAmbiguousCreate(t *testing.T) {
	t.Parallel()
	const collection = "/v1/regions/east/projects/example/compute/clusters"
	const evidence = "API audit 317 confirms the create never committed"
	path := filepath.Join(t.TempDir(), "hardware-names")
	const endpoint = "https://api.example.test"
	const runID = "test-run"
	if err := realapi.StartHardwareSweep(path, runID, endpoint); err != nil {
		t.Fatal(err)
	}
	list := realapi.SweepList{Path: path, Run: runID, Endpoint: endpoint}
	for _, status := range []int{http.StatusBadGateway, http.StatusGatewayTimeout} {
		req, err := realapi.RecordSweepCreateRequest(list, httptest.NewRequest(http.MethodPost, collection, nil))
		if err != nil {
			t.Fatal(err)
		}
		if err := realapi.RecordSweepCreateAnswer(&http.Response{Request: req, StatusCode: status}); err != nil {
			t.Fatal(err)
		}
	}
	environment := env{"K0RDENT_ENDPOINT": endpoint, realapi.HardwareSweepNames: path, realapi.HardwareSweepRun: runID}
	var out bytes.Buffer
	if code := run([]string{"hardware-sweep-review"}, environment, &out, &out); code != 0 {
		t.Fatalf("listing pending creates exited %d: %s", code, &out)
	}
	receipts := strings.Fields(out.String())
	if len(receipts) != 4 || receipts[1] != collection || receipts[3] != collection || receipts[0] == receipts[2] {
		t.Fatalf("expected two scoped receipts: %s", &out)
	}
	review := func(key, reason string, want int) {
		t.Helper()
		out.Reset()
		if code := run([]string{"hardware-sweep-review", key, reason}, environment, &out, &out); code != want {
			t.Fatalf("recording audit evidence exited %d, want %d: %s", code, want, &out)
		}
	}
	review("unknown", evidence, 1)
	review(receipts[0], "", 1)
	review(receipts[0], evidence, 0)
	review(receipts[0], evidence, 1)
	got, err := realapi.ReadHardwareSweep(path, runID, endpoint)
	if err != nil || len(got.Damaged) != 1 || !strings.Contains(got.Damaged[0], receipts[2]) || len(got.Made) != 0 {
		t.Fatalf("review changed another receipt or gave delete authority: %+v, %v", got, err)
	}
	review(receipts[2], "API audit 318 confirms deletion of the recovered UID", 0)
	got, err = realapi.ReadHardwareSweep(path, runID, endpoint)
	if err != nil || len(got.Damaged) != 0 || len(got.Made) != 0 {
		t.Fatalf("the original list can't be swept after review: %+v, %v", got, err)
	}
	if raw, err := os.ReadFile(path); err != nil || !strings.Contains(string(raw), evidence) {
		t.Fatalf("the list lost the audit evidence: %v", err)
	}
	if code := run([]string{"hardware-sweep-review"}, environment, io.Discard, io.Discard); code != 0 {
		t.Errorf("listing the resolved run exited %d", code)
	}
}
