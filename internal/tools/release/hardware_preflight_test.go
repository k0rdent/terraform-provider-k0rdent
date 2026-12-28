package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestHardwareStorageRequiresCompleteEvidenceOfUnavailableStorage(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body, reason string
	}{
		{"empty catalog", platformEmptyShareTypePage, "zero share types"},
		{"omitted empty list", `{"totalCount":0}`, "zero share types"},
		{"contradictory zero", `{"shareTypes":[{"state":"active"}],"totalCount":0}`, ""},
		{"next page", `{"shareTypes":[],"totalCount":0,"nextPageToken":"more"}`, ""},
		{"inactive class", `{"shareTypes":[{"state":"creating"}],"totalCount":1}`, "no active storage share type"},
		{"active class", `{"shareTypes":[{"state":"active"}],"totalCount":1}`, ""},
		{"state absent", `{"shareTypes":[{}],"totalCount":1}`, ""},
		{"no-parameter reply", `{"shareTypes":[]}`, ""},
		{"truncated catalog", `{"shareTypes":[],"totalCount":1}`, ""},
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
			step := releaseStep{CLI: hardwareTerraform, Step: stepStorage}
			settings := hardwarePreflightEnv(api.URL, api.URL)
			err := checkHardwareStorage(t.Context(), settings)
			row := failedHardwareRow(step, err)
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("unexpected storage wait: %v", err)
				}
			} else if !errors.Is(err, errHardwareStorageUnavailable) || !qualifiesForHardwareWait(row) || !strings.Contains(row.Reason, tc.reason) {
				t.Fatalf("storage catalog returned %+v, %v, want hardware wait for %q", row, err, tc.reason)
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
		{name: "quota_floor", headroom: "2", gpus: []int{3}, wantFree: []int64{3}},
		{name: "quota_zero", headroom: "0", gpus: []int{3}, wantErr: "0-node release budget, need at least 2", insufficient: true, wantFree: []int64{3}},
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
			if wantHeadroom, parseErr := strconv.ParseInt(tt.headroom, 10, 64); parseErr == nil {
				if capacity.QuotaHeadroom == nil || *capacity.QuotaHeadroom != wantHeadroom {
					t.Errorf("want quota headroom %d, got %+v", wantHeadroom, capacity)
				}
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

const hardwareEmptyQuotaView = `{"dimensions":[]}`

func TestHardwareCapacityBudgetFromProjectQuota(t *testing.T) {
	const noMeasuredHeadroom = "project quota has no unambiguous measured node_count headroom"
	const none = "the platform doesn't keep this project at the run's servers: neither project project-a nor its organization has an enforced node quota. Set one of at most REAL_API_NODE_BUDGET=3"
	const tenant = `{"scope":"tenant","targetId":"org-a","limit":3,"used":0,"headroom":3}`
	for _, tc := range []struct {
		name, quotaView, cap, wantErr string
		wantBudget                    int64
	}{
		{name: "no quota at all", quotaView: hardwareEmptyQuotaView, cap: "3", wantErr: none},
		{name: "only other dimensions", cap: "3", wantErr: none,
			quotaView: `{"dimensions":[{"dimension":"storage","enforced":true,"headroom":1,"scopes":[{"scope":"tenant","targetId":"org-a","headroom":1}]}]}`},
		{name: "a limit that isn't enforced", cap: "3", wantErr: none,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":false,"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":3}]}]}`},
		{name: "no limit at any scope", cap: "3", wantErr: none,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":3,"scopes":[{"scope":"tenant","targetId":"org-a","used":0},{"scope":"project","targetId":"project-a","used":0}]}]}`},
		{name: "only the organization's quota", cap: "3", wantBudget: 3, quotaView: organizationQuotaView(3, 3)},
		{name: "the organization's quota beside a project without a limit", cap: "3", wantBudget: 3,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":3,"scopes":[` + tenant + `,{"scope":"project","targetId":"project-a","used":0}]}]}`},
		{name: "an organization's quota above the cap", cap: "3", quotaView: organizationQuotaView(4, 1),
			wantErr: "the platform doesn't keep this project at the run's servers: the lowest node quota of project project-a and its organization is 4, above REAL_API_NODE_BUDGET=3"},
		{name: "the project's lower quota", cap: "3", wantBudget: 3, quotaView: bothQuotasView(8, 7, 3, 1)},
		{name: "the organization's lower quota", cap: "3", wantBudget: 2, quotaView: bothQuotasView(2, 1, 3, 1)},
		{name: "a quota above the cap", cap: "3",
			wantErr:   "the platform doesn't keep this project at the run's servers: the lowest node quota of project project-a and its organization is 4, above REAL_API_NODE_BUDGET=3",
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":3,"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":4,"used":1,"headroom":3}]}]}`},
		{name: "a quota below the cap", cap: "3", wantBudget: 2,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":2,"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":2,"used":0,"headroom":2}]}]}`},
		{name: "a server of somebody else", cap: "3", wantBudget: 3,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":1,"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":3,"used":2,"headroom":1}]}]}`},
		{name: "enforced quota with nil headroom", cap: "3", wantErr: noMeasuredHeadroom,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":null,"scopes":[{"scope":"tenant","targetId":"org-a"}]}]}`},
		{name: "over-limit quota with nonzero headroom", cap: "3", wantErr: noMeasuredHeadroom,
			quotaView: `{"dimensions":[{"dimension":"node_count","enforced":true,"overLimit":true,"headroom":1,"scopes":[{"scope":"tenant","targetId":"org-a","headroom":1}]}]}`},
		{name: "invalid view missing dimensions array", quotaView: `{}`, cap: "3",
			wantErr: "invalid project quota response: response has no quota dimensions array"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(hardwareQuotaViewHTTP(t, tc.quotaView))
			t.Cleanup(api.Close)
			prom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.wantErr != "" {
					t.Error("refused quota reached the capacity pool check")
				}
				hardwareCapacityHTTP(t, []int{3}, 0, "").ServeHTTP(w, r)
			}))
			t.Cleanup(prom.Close)
			e := hardwarePreflightEnv(api.URL, prom.URL)
			e[hardwareNodeBudget] = tc.cap
			capacity, err := checkHardwareCapacity(t.Context(), e)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("preflight error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || capacity.Budget != tc.wantBudget {
				t.Fatalf("preflight budget = %d, error = %v, want budget %d", capacity.Budget, err, tc.wantBudget)
			}
			if len(capacity.Pools) != 1 || capacity.Pools[0].Free != 3 {
				t.Fatalf("preflight pools = %+v, want one checked pool with 3 free nodes", capacity.Pools)
			}
		})
	}
}

func TestHardwareQuotaHeadroomRejectsContradictoryScopes(t *testing.T) {
	const quotaReply = `{"dimensions":[{"dimension":"node_count","unit":"count","enforced":true,
		"overLimit":false,"headroom":3,"bindingScope":"tenant","scopes":[
		{"scope":"tenant","targetId":%q,"limit":7,"used":4,"headroom":3,"overLimit":false},
		{"scope":"project","targetId":%q,"limit":4,"used":%d,"headroom":%d,"overLimit":false}]}]}`
	for _, tc := range []struct {
		name, org, project, wantErr string
		projectHeadroom             int
	}{
		{name: "project_has_no_headroom", org: "org-a", project: "project-a", projectHeadroom: 0,
			wantErr: "quota dimension headroom exceeds a reported scope's headroom"},
		{name: "wrong_organization", org: "org-b", project: "project-a", projectHeadroom: 4,
			wantErr: "response identifies a different quota target"},
		{name: "wrong_project", org: "org-a", project: "project-b", projectHeadroom: 4,
			wantErr: "response identifies a different quota target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doer := hardwareQuotaDoer(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/regions/global/organizations/org-a/projects/project-a/quota" {
					t.Fatalf("unexpected quota request %s %s", req.Method, req.URL.Path)
				}
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, quotaReply, tc.org, tc.project, 4-tc.projectHeadroom, tc.projectHeadroom)
				return w.Result(), nil
			})
			api, err := k0rdent.NewClientWithResponses("https://quota.example.test", k0rdent.WithHTTPClient(doer))
			if err != nil {
				t.Fatal(err)
			}
			got, err := cappedQuota(t.Context(), api, "org-a", "project-a", mostServers)
			if got.Limit != nil || err == nil || !strings.Contains(err.Error(), tc.wantErr) || errors.Is(err, errHardwareCapacityInsufficient) {
				t.Fatalf("cappedQuota = (%v, %v), want invalid quota response containing %q", got, err, tc.wantErr)
			}
		})
	}
}

type hardwareQuotaDoer func(*http.Request) (*http.Response, error)

func (do hardwareQuotaDoer) Do(req *http.Request) (*http.Response, error) { return do(req) }

func TestHardwareCapacityPreflightRejectsInvalidScope(t *testing.T) {
	for _, tc := range []struct {
		name  string
		key   string
		value string
	}{
		{name: "organization", key: "REAL_API_ORGANIZATION_ID", value: "../org"},
		{name: "region", key: "K0RDENT_REGION", value: ""},
		{name: "empty_pools", key: "REAL_API_CAPACITY_POOLS", value: ""},
		{name: "invalid_budget", key: hardwareNodeBudget, value: "three"},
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
	binding := `"project"`
	if headroom == "" {
		headroom = "null"
		binding = "null"
	}
	body := fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":%s,"bindingScope":%s,"remaining":99,
		"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":%s,"used":0,"headroom":%s}]}]}`, headroom, binding, headroom, headroom)
	return hardwareQuotaViewHTTP(t, body)
}

// projectQuotaView is a project whose own quota is enforced.
func projectQuotaView(limit, used int) string {
	return fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":%[3]d,"bindingScope":"project",
		"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":"project-a","limit":%[1]d,"used":%[2]d,"headroom":%[3]d}]}]}`, limit, used, max(0, limit-used))
}

// organizationQuotaView is the answer of 2026-12-27 for a project that only its
// organization's quota bounds.
func organizationQuotaView(limit, used int) string {
	return fmt.Sprintf(`{"dimensions":[{"bindingScope":"tenant","dimension":"node_count","enforced":true,"headroom":%[3]d,"limit":%[1]d,"remaining":%[3]d,
		"scopes":[{"headroom":%[3]d,"limit":%[1]d,"scope":"tenant","targetId":"org-a","used":%[2]d}],"used":%[2]d}]}`, limit, used, max(0, limit-used))
}

// bothQuotasView is a project with a limit of its own in an organization with one.
func bothQuotasView(orgLimit, orgUsed, limit, used int) string {
	org, own := max(0, orgLimit-orgUsed), max(0, limit-used)
	binding := "project"
	if org < own {
		binding = "tenant"
	}
	return fmt.Sprintf(`{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":%d,"bindingScope":%q,"scopes":[
		{"scope":"tenant","targetId":"org-a","limit":%d,"used":%d,"headroom":%d},
		{"scope":"project","targetId":"project-a","limit":%d,"used":%d,"headroom":%d}]}]}`, min(org, own), binding, orgLimit, orgUsed, org, limit, used, own)
}

const platformClusterList = "/v1/regions/region-a/projects/project-a/compute/clusters"

func hardwareQuotaViewHTTP(t *testing.T, body string) http.Handler {
	t.Helper()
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
			_, _ = fmt.Fprint(w, body)
		case "GET " + platformClusterList:
			_, _ = fmt.Fprint(w, `{"clusters":[],"offset":0,"totalCount":0}`)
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
