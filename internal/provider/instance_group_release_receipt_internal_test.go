package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestReview3PrivateReceiptSizes(t *testing.T) {
	const groupPath = "/v1/regions/test/projects/test/compute/instance-groups/pig"
	const hostPath = "/v1/regions/test/projects/test/compute/instances"
	const poolUID = "30000000-0000-4000-8000-000000000000"
	const named = "inst-20000000000040008000000000000000"
	var pages int
	wire := retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch req.URL.Path {
		case groupPath:
			body := deletingGroupBody("active")
			body["nodePools"] = []any{map[string]any{
				"id": poolUID, "nodePool": "hosts", "desiredCount": maxCatalogRows,
				"readyCount": maxCatalogRows, "notReadyCount": 0,
			}}
			writeTestJSON(t, w, http.StatusOK, body)
		case hostPath:
			pages++
			writeTestJSON(t, w, http.StatusOK, releaseReceiptCatalogPage(t, req.URL.Query().Get("pageToken"), poolUID))
		case "/v1/regions/test/projects/test/networking/vpcs":
			writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
		}
		return w.Result(), nil
	})
	run := groupRecoveryProtocol(t, wire, time.Second)
	initial := run(maxCatalogRows)
	prior, private := initial.read(initial.config, nil)
	shrink := run(maxCatalogRows-1, named)
	plan := shrink.plan(prior, private)
	if want := cappedPager(instancePageSize).maxPages; pages != want {
		t.Fatalf("listed %d pages, want %d", pages, want)
	}
	if stage := groupProtocolReceiptStage(t, plan.private, groupShrinkKey.name); stage != "release-planned" {
		t.Fatalf("expected a planned release receipt, got %q", stage)
	}
	if size := len(plan.private); size > 2*1024 {
		t.Fatalf("planned private state is %d bytes for %d hosts, want at most 2 KiB", size, maxCatalogRows)
	}
	t.Logf("planned private state for %d hosts: %d bytes", maxCatalogRows, len(plan.private))
}

func releaseReceiptCatalogPage(t *testing.T, token, poolUID string) map[string]any {
	t.Helper()
	start := 0
	if token != "" {
		var err error
		start, err = strconv.Atoi(token)
		if err != nil {
			t.Fatal(err)
		}
	}
	end := min(start+instancePageSize, maxCatalogRows)
	rows := make([]map[string]any, 0, end-start)
	for i := start; i < end; i++ {
		uid := fmt.Sprintf("20000000-0000-4000-8000-%012x", i)
		rows = append(rows, map[string]any{
			"id": "inst-" + strings.ReplaceAll(uid, "-", ""), "uid": uid,
			"instanceGroupId": "pig", "instanceGroupUuid": identityHeld,
			"nodePool": "hosts", "nodePoolUuid": poolUID, "state": "not_provisioned",
		})
	}
	page := map[string]any{"instances": rows}
	if end < maxCatalogRows {
		page["nextPageToken"] = strconv.Itoa(end)
	}
	return page
}

func TestGroupReleaseReceiptDecodesLegacySurvivors(t *testing.T) {
	raw := []byte(`{"Survivors":{"second":{"UID":"second","Pool":"cpu","PoolUID":"pool-2"},"first":{"UID":"first","Pool":"gpu","PoolUID":"pool-1"}}}`)
	var receipt groupShrinkReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		t.Fatal(err)
	}
	hosts := map[string]groupHost{
		"first":  {UID: "first", Pool: "gpu", PoolUID: "pool-1"},
		"second": {UID: "second", Pool: "cpu", PoolUID: "pool-2"},
	}
	digest, err := groupHostDigest(hosts)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.SurvivorDigest != digest {
		t.Fatal("legacy and live survivor identities produced different digests")
	}
	hosts["second"] = groupHost{UID: "second", Pool: "cpu", PoolUID: "replacement-pool"}
	digest, err = groupHostDigest(hosts)
	if err != nil {
		t.Fatal(err)
	}
	if receipt.SurvivorDigest == digest {
		t.Fatal("survivor pool identity changed without changing the digest")
	}
}
