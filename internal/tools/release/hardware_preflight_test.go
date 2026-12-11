package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestHardwareWalkthroughCountsConcurrentNodes(t *testing.T) {
	t.Parallel()
	one := int32(1)
	worker := k0rdent.ClusterTypeNodePool{Id: "worker", Role: k0rdent.NodePoolRoleWorker, NodeCountMin: &one, NodeCountDefault: &one}
	controlPlane := k0rdent.ClusterTypeNodePool{Id: "control-plane", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: &one}
	if got, err := hardwareWalkthroughNodes([]k0rdent.ClusterTypeNodePool{controlPlane, worker}); err != nil || got != 4 {
		t.Fatalf("standard cluster and group need four nodes, got %d, %v", got, err)
	}
	worker.NodeCountMin = nil
	if got, err := hardwareWalkthroughNodes([]k0rdent.ClusterTypeNodePool{controlPlane, worker}); err != nil || got != 3 {
		t.Fatalf("empty cluster worker pool and one bare host need three nodes, got %d, %v", got, err)
	}
	controlPlane.NodeCountDefault = nil
	if _, err := hardwareWalkthroughNodes([]k0rdent.ClusterTypeNodePool{controlPlane, worker}); err == nil {
		t.Fatal("unknown control-plane size was accepted")
	}
}

func hardwareWalkthroughSizeFailure(t *testing.T) (releaseProofRow, error) {
	t.Helper()
	token := hardwareQuotaHTTP(t, "3")
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/region-a/compute/cluster-types/too-large" {
			token.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"status":"available","nodePools":[
			{"id":"control-plane","role":"control-plane","nodeCountDefault":1},
			{"id":"worker","role":"worker","nodeCountMin":1,"nodeCountDefault":1}]}`)
	}))
	t.Cleanup(api.Close)
	e := hardwarePreflightEnv(api.URL, api.URL)
	e["REAL_API_CLUSTER_TYPE"] = "too-large"

	return performHardwareStep(t.Context(), releaseStep{hardwareTerraform, stepRest}, func(ctx context.Context, _ releaseStep) error {
		return checkHardwareWalkthroughSize(ctx, e)
	})
}

func TestHardwareWalkthroughSizeIsNotAHardwareWait(t *testing.T) {
	t.Parallel()
	row, err := hardwareWalkthroughSizeFailure(t)
	if err == nil || !strings.Contains(err.Error(), "above the 3-node release budget") {
		t.Fatalf("walkthrough size error = %v", err)
	}
	if !errors.Is(err, errHardwareWalkthroughSize) || errors.Is(err, errHardwareCapacityInsufficient) {
		t.Fatalf("walkthrough size error has the wrong classification: %v", err)
	}
	if row.WaitingForHardware || qualifiesForHardwareWait(row) {
		t.Fatalf("walkthrough configuration was accepted as a hardware wait: %+v", row)
	}
}

func TestHardwareWalkthroughSizeJournalNamesConfiguration(t *testing.T) {
	row, failure := hardwareWalkthroughSizeFailure(t)
	bin := t.TempDir()
	kubectl := filepath.Join(bin, "kubectl")
	if err := os.WriteFile(kubectl, []byte("#!/bin/sh\nprintf '{\"items\":[]}'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	driver := hardwareReleaseDriver{directory: t.TempDir()}
	if err := driver.record(row, failure); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(driver.directory, "hardware-results.jsonl")) //nolint:gosec // the test's journal
	if err != nil {
		t.Fatal(err)
	}
	var entry hardwareJournalEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Failure != "walkthrough configuration" {
		t.Fatalf("journal failure source = %q, want walkthrough configuration", entry.Failure)
	}
}

func TestHardwareStorageRequiresCompleteEvidenceOfUnavailableStorage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body  string
		unavailable bool
	}{
		{"empty catalog", `{"shareTypes":[],"totalCount":0}`, true},
		{"inactive class", `{"shareTypes":[{"state":"creating"}],"totalCount":1}`, true},
		{"active class", `{"shareTypes":[{"state":"active"}],"totalCount":1}`, false},
		{"state absent", `{"shareTypes":[{}],"totalCount":1}`, false},
		{"count absent", `{"shareTypes":[]}`, false},
		{"truncated catalog", `{"shareTypes":[],"totalCount":1}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token := hardwareQuotaHTTP(t, "3")
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/regions/region-a/storage/share-types" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprint(w, tc.body)
					return
				}
				token.ServeHTTP(w, r)
			}))
			t.Cleanup(api.Close)
			err := checkHardwareStorage(t.Context(), hardwarePreflightEnv(api.URL, api.URL))
			if tc.unavailable && !errors.Is(err, errHardwareStorageUnavailable) || !tc.unavailable && err != nil {
				t.Fatalf("storage catalog returned %v, want unavailable = %t", err, tc.unavailable)
			}
		})
	}
}

func TestStorageShortCatalogPage(t *testing.T) {
	t.Parallel()
	token := hardwareQuotaHTTP(t, "3")
	offsets := make(chan string, 3)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/regions/region-a/storage/share-types" {
			token.ServeHTTP(w, r)
			return
		}
		offset := r.URL.Query().Get("offset")
		offsets <- offset
		w.Header().Set("Content-Type", "application/json")
		const inactive = `{"state":"creating"}`
		entries := inactive
		switch offset {
		case "0":
			entries = strings.Repeat(inactive+",", 498) + inactive
		case "499":
			entries = inactive + "," + inactive
		}
		_, _ = fmt.Fprintf(w, `{"shareTypes":[%s],"totalCount":501}`, entries)
	}))
	t.Cleanup(api.Close)
	err := checkHardwareStorage(t.Context(), hardwarePreflightEnv(api.URL, api.URL))
	close(offsets)
	var seen []string
	for offset := range offsets {
		seen = append(seen, offset)
	}
	if err != nil || strings.Join(seen, ",") != "0,500" {
		t.Fatalf("offsets = %v and err = %v, want offsets 0 and 500 with an inconclusive result", seen, err)
	}
}

func TestHardwareCapacityPreflight(t *testing.T) {
	tests := []struct {
		name         string
		headroom     string
		poolSpec     string
		gpus         []int
		sourceAge    int64
		kind         string
		wantErr      string
		insufficient bool
		wantFree     []int64
	}{
		{name: "enough", headroom: "3", gpus: []int{3}, wantFree: []int64{3}},
		{name: "quota_short", headroom: "2", gpus: []int{3}, wantErr: "headroom is 2, need 3", insufficient: true, wantFree: []int64{3}},
		{name: "free_short", headroom: "8", gpus: []int{2}, wantErr: "has 2 free, need 3", insufficient: true, wantFree: []int64{2}},
		{name: "zero_is_measured", headroom: "8", gpus: []int{0}, wantErr: "has 0 free, need 3", insufficient: true, wantFree: []int64{0}},
		{name: "stale_source", headroom: "8", gpus: []int{8}, sourceAge: 181, wantErr: "stale or future source timestamp"},
		{name: "missing_source", headroom: "8", wantErr: "no free capacity series"},
		{name: "missing_with_quota_short", headroom: "2", wantErr: "no free capacity series"},
		{name: "missing_quota", gpus: []int{8}, wantErr: "no unambiguous measured node_count headroom"},
		{name: "held_surplus_excluded", headroom: "8", gpus: []int{8}, kind: "held_surplus", wantErr: "outside the requested free capacity pool"},
		{name: "replicas_not_summed", headroom: "8", gpus: []int{2, 2}, wantErr: "has 2 free, need 3", insufficient: true, wantFree: []int64{2}},
		{name: "replicas_disagree", headroom: "8", gpus: []int{2, 8}, wantErr: "disagrees between matching series"},
		{name: "split", headroom: "4", poolSpec: "bmaas/gpu=2 bmaas/cpu=1", gpus: []int{2}, wantFree: []int64{2, 6}},
		{name: "split_gpu_short", headroom: "4", poolSpec: "bmaas/gpu=2 bmaas/cpu=1", gpus: []int{1}, wantErr: "gpu has 1 free, need 2", insufficient: true, wantFree: []int64{1, 6}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := httptest.NewServer(hardwareQuotaHTTP(t, tt.headroom))
			t.Cleanup(api.Close)
			prom := httptest.NewServer(hardwareCapacityHTTP(t, tt.gpus, tt.sourceAge, tt.kind))
			t.Cleanup(prom.Close)
			e := hardwarePreflightEnv(api.URL, prom.URL)
			if tt.poolSpec != "" {
				e["REAL_API_CAPACITY_POOLS"] = tt.poolSpec
			}

			capacity, err := checkHardwareCapacity(t.Context(), e)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("capacity check: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("capacity check error = %v, want %q", err, tt.wantErr)
			}
			if errors.Is(err, errHardwareCapacityInsufficient) != tt.insufficient {
				t.Fatalf("capacity check error = %v, want measured shortage %t", err, tt.insufficient)
			}
			if wantHeadroom, parseErr := strconv.ParseInt(tt.headroom, 10, 64); parseErr == nil && capacity.QuotaHeadroom != wantHeadroom {
				t.Errorf("quota headroom = %d, want %d", capacity.QuotaHeadroom, wantHeadroom)
			}
			if len(capacity.Pools) != len(tt.wantFree) {
				t.Fatalf("pools = %+v, want free counts %v", capacity.Pools, tt.wantFree)
			}
			for i, want := range tt.wantFree {
				if actual := capacity.Pools[i].Free; actual != want {
					t.Errorf("pool %d free = %d, want %d", i, actual, want)
				}
			}
		})
	}
}

func TestHardwareCapacityPreflightRejectsInvalidScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value string
	}{
		{name: "organization", key: "REAL_API_ORGANIZATION_ID", value: "../org"},
		{name: "region", key: "K0RDENT_REGION", value: ""},
		{name: "wrong_node_total", key: "REAL_API_CAPACITY_POOLS", value: "bmaas/gpu=2"},
		{name: "repeated_pool", key: "REAL_API_CAPACITY_POOLS", value: "bmaas/gpu=2 bmaas/gpu=1"},
		{name: "url_userinfo", key: "REAL_API_PROMETHEUS_URL", value: "https://user:fixture-secret@example.com/api/v1/query"},
		{name: "url_cleartext", key: "REAL_API_PROMETHEUS_URL", value: "http://example.com/api/v1/query"},
		{name: "url_query", key: "REAL_API_PROMETHEUS_URL", value: "https://example.com/api/v1/query?token=fixture-secret"},
		{name: "token_newline", key: "REAL_API_PROMETHEUS_TOKEN", value: "fixture-secret\r\nOther: value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				t.Error("invalid scope made an HTTP request")
				w.WriteHeader(http.StatusBadRequest)
			}))
			t.Cleanup(s.Close)
			e := hardwarePreflightEnv(s.URL, s.URL)
			e[tc.key] = tc.value

			_, err := checkHardwareCapacity(t.Context(), e)
			if err == nil || !strings.Contains(err.Error(), tc.key) || strings.Contains(err.Error(), "fixture-secret") ||
				errors.Is(err, errHardwareCapacityInsufficient) {
				t.Fatalf("capacity check error = %v, want a sanitized %s configuration error", err, tc.key)
			}
		})
	}
}

func TestHardwareCapacityPreflightSanitizesRemoteErrors(t *testing.T) {
	api := httptest.NewServer(hardwareQuotaHTTP(t, "3"))
	t.Cleanup(api.Close)
	noRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("Prometheus request followed a redirect")
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(noRedirect.Close)
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", noRedirect.URL)
		http.Error(w, "fixture-prom-secret", http.StatusFound)
	}))
	t.Cleanup(prom.Close)
	e := hardwarePreflightEnv(api.URL, prom.URL)

	_, err := checkHardwareCapacity(t.Context(), e)
	if err == nil || !strings.Contains(err.Error(), "HTTP 302") || strings.Contains(err.Error(), "fixture-prom-secret") ||
		errors.Is(err, errHardwareCapacityInsufficient) {
		t.Fatalf("capacity check error = %v, want a sanitized redirect error", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = checkHardwareCapacity(cancelled, e)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("capacity check error = %v, want context cancellation", err)
	}
}

func TestHardwareCapacityPreflightBoundsPrometheusResponse(t *testing.T) {
	api := httptest.NewServer(hardwareQuotaHTTP(t, "3"))
	t.Cleanup(api.Close)
	prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, strings.Repeat("x", (1<<20)+1))
	}))
	t.Cleanup(prom.Close)

	_, err := checkHardwareCapacity(t.Context(), hardwarePreflightEnv(api.URL, prom.URL))
	if err == nil || !strings.Contains(err.Error(), "exceeds the 1 MiB limit") ||
		errors.Is(err, errHardwareCapacityInsufficient) {
		t.Fatalf("capacity check error = %v, want an oversized response error", err)
	}
}

func hardwarePreflightEnv(apiURL, prometheusURL string) env {
	return env{
		"K0RDENT_ENDPOINT":          apiURL,
		"K0RDENT_CLIENT_ID":         "fixture-client",
		"K0RDENT_CLIENT_SECRET":     "fixture-api-secret",
		"K0RDENT_PROJECT":           "project-a",
		"K0RDENT_REGION":            "region-a",
		"REAL_API_ORGANIZATION_ID":  "org-a",
		"REAL_API_PROMETHEUS_URL":   prometheusURL + "/prometheus/api/v1/query",
		"REAL_API_PROMETHEUS_TOKEN": "fixture-prom-secret",
		"REAL_API_CAPACITY_POOLS":   "bmaas/gpu=3",
	}
}

func hardwareQuotaHTTP(t *testing.T, headroom string) http.Handler {
	t.Helper()
	if headroom == "" {
		headroom = "null"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/regions/global/auth/token":
			var grant struct {
				GrantType    string `json:"grant_type"`
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
			}
			if err := json.NewDecoder(r.Body).Decode(&grant); err != nil || grant.GrantType != "client_credentials" ||
				grant.ClientID != "fixture-client" || grant.ClientSecret != "fixture-api-secret" {
				t.Error("expected service account mint request")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprint(w, `{"access_token":"fixture-quota-token","token_type":"Bearer","expires_in":900}`)
		case "GET /v1/regions/global/organizations/org-a/projects/project-a/quota":
			if r.Header.Get("Authorization") != "Bearer fixture-quota-token" {
				t.Error("expected the minted token on project quota")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_, _ = fmt.Fprintf(w, `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":%s,"remaining":99}]}`, headroom)
		default:
			t.Errorf("unexpected quota request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func hardwareCapacityHTTP(t *testing.T, gpuCounts []int, sourceAge int64, kind string) http.Handler {
	t.Helper()
	if kind == "" {
		kind = "free"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/prometheus/api/v1/query" ||
			r.Header.Get("Authorization") != "Bearer fixture-prom-secret" {
			t.Error("expected the scoped Prometheus request with its separate bearer token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		values := r.URL.Query()
		now, err := strconv.ParseInt(values.Get("time"), 10, 64)
		if err != nil {
			t.Error("expected a pinned Prometheus evaluation time")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		query := values.Get("query")
		source := strings.HasPrefix(query, "timestamp(") && strings.HasSuffix(query, ")")
		if source {
			query = strings.TrimSuffix(strings.TrimPrefix(query, "timestamp("), ")")
		}

		var machineType string
		var counts []int
		switch query {
		case `bmaas_pool_servers{kind="free",provider="bmaas",region="region-a",machine_type="gpu"}`:
			machineType, counts = "gpu", gpuCounts
		case `bmaas_pool_servers{kind="free",provider="bmaas",region="region-a",machine_type="cpu"}`:
			machineType, counts = "cpu", []int{6}
		default:
			t.Errorf("unexpected Prometheus selector %q", query)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		rows := make([]map[string]any, 0, len(counts))
		for i, count := range counts {
			metric := map[string]string{
				"kind": kind, "provider": "bmaas", "region": "region-a", "machine_type": machineType,
				"instance": strconv.Itoa(i),
			}
			sample := strconv.Itoa(count)
			if source {
				sample = strconv.FormatInt(now-sourceAge, 10)
			} else {
				metric["__name__"] = "bmaas_pool_servers"
			}
			rows = append(rows, map[string]any{"metric": metric, "value": []any{now, sample}})
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"status": "success", "data": map[string]any{"resultType": "vector", "result": rows},
		}); err != nil {
			t.Errorf("write Prometheus fixture: %v", err)
		}
	})
}
