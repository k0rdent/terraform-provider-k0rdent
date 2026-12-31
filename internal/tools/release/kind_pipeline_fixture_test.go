package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestKindFixtureRequiresExplicitLoopbackAndKind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, gateway, kube, want string }{
		{"network endpoint", "http://192.0.2.8:21000", "kind-test", "explicit loopback"},
		{"loopback lookalike", "http://localhost.example:21000", "kind-test", "explicit loopback"},
		{"gateway user info", "http://fixture@localhost:21000", "kind-test", "explicit loopback"},
		{"ambient cluster", "http://localhost:21000", "", "explicitly name a kind- context"},
		{"remote context", "http://localhost:21000", "production", "explicitly name a kind- context"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := env{"K0RDENT_ENDPOINT": tc.gateway, "REAL_API_KUBE_CONTEXT": tc.kube,
				"K0RDENT_REGION": "local", "K0RDENT_PROJECT": "fixture-project"}
			for _, args := range [][]string{{"run", "manifest.json", "/bin/sh"},
				{kindFixtureWalkthrough, "manifest.json", "/bin/sh"}, {"killed-update", "manifest.json", "/bin/sh"},
				{"cleanup", "manifest.json"}} {
				err := runKindPipelineFixture(t.Context(), args, e, &bytes.Buffer{})
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("%s target error = %v, want %s", args[0], err, tc.want)
				}
			}
		})
	}
	for _, args := range [][]string{{kindFixtureWalkthrough, "manifest.json"},
		{kindFixtureWalkthrough, "manifest.json", "/bin/sh", "/bin/sh"}} {
		if err := runKindPipelineFixture(t.Context(), args, nil, &bytes.Buffer{}); err == nil || !strings.HasPrefix(err.Error(), "usage:") {
			t.Fatalf("walkthrough accepted %d CLIs: %v", len(args)-2, err)
		}
	}
}

func TestKindKilledUpdateUsesOneWorkerPool(t *testing.T) {
	t.Parallel()
	mode := kindPipelineFixtureMode("TestAccPipeline_KilledUpdate")
	fixture := kindPipelineFixture{mode: mode}
	if got := fixture.hostCount(); got != 3 {
		t.Errorf("%s fixture seeds %d hosts, want three", mode, got)
	}
	body := fixture.clusterTypeBody()
	k8s, ok := body["k8s"].(map[string]any)
	if !ok {
		t.Fatalf("%s cluster type has no Kubernetes configuration", mode)
	}
	control, ok := k8s["controlPlane"].(map[string]any)
	if !ok || control["type"] != "standalone" || control["replicas"] != 1 {
		t.Errorf("%s control plane = %v, want one standalone replica", mode, control)
	}
	pools, ok := body["nodePools"].([]map[string]any)
	if !ok || len(pools) != 2 {
		t.Fatalf("%s pools = %v, want one control-plane pool and one GPU pool", mode, pools)
	}
	cp, gpu := pools[0], pools[1]
	if cp["id"] != "control-plane" || cp["role"] != "control-plane" || cp["nodeCountDefault"] != 1 {
		t.Errorf("%s control-plane pool = %v, want one node", mode, cp)
	}
	if gpu["id"] != "gpu-worker" || gpu["role"] != "worker" || gpu["nodeCountMin"] != 0 ||
		gpu["nodeCountDefault"] != 2 || gpu["nodeCountMax"] != 2 {
		t.Errorf("%s GPU pool = %v, want two nodes with bounds zero through two", mode, gpu)
	}
}

func TestKindWalkthroughReservesBothWorkerPools(t *testing.T) {
	t.Parallel()
	fixture := kindPipelineFixture{mode: kindFixtureWalkthrough}
	if got := fixture.hostCount(); got != 4 {
		t.Fatalf("walkthrough fixture seeds %d hosts, want four including the growth slot", got)
	}
	pools, ok := fixture.clusterTypeBody()["nodePools"].([]map[string]any)
	if !ok || len(pools) != 3 {
		t.Fatalf("walkthrough pools = %v, want one control plane and two workers", pools)
	}
	for _, pool := range pools[1:] {
		if pool["role"] != "worker" || pool["nodeCountMin"] != 0 {
			t.Errorf("walkthrough pool %v must support workers and allow draining to zero", pool)
		}
	}
	gpu := pools[2]
	labels, ok := gpu["labels"].(map[string]string)
	if !ok || labels["accelerator"] != "gpu" || labels["node.kubernetes.io/gpu"] != "true" {
		t.Errorf("walkthrough GPU pool lacks its default labels: %v", gpu)
	}
	taints, ok := gpu["taints"].([]map[string]string)
	if !ok || len(taints) != 1 || taints[0]["key"] != "gpu" || taints[0]["effect"] != "NoSchedule" {
		t.Errorf("walkthrough GPU pool lacks its default taint: %v", gpu)
	}
}

func TestKindFixtureRejectsKindNamePointingAtRemoteKubernetes(t *testing.T) {
	t.Parallel()
	target := kindFixtureTarget{Context: "kind-remote"}
	err := target.validateCluster(func(args ...string) (string, error) {
		if len(args) > 1 && args[0] == "config" {
			return "https://192.0.2.8:6443", nil
		}
		t.Fatalf("queried %v before validating the Kubernetes endpoint", args)
		return "", nil
	})
	if err == nil || !strings.Contains(err.Error(), "loopback kind API server") {
		t.Fatalf("target error = %v, want the network guard to refuse it", err)
	}
}

func TestKindFixtureMatchesTheAuthCallbackByLoopbackPortAndPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, callback string
		wantError      bool
	}{
		{name: "equivalent loopback", callback: "http://localhost:21083/v1/regions/global/auth/callback"},
		{name: "different port", callback: "http://localhost:18083/v1/regions/global/auth/callback", wantError: true},
		{name: "different path", callback: "http://localhost:21083/v1/regions/other/auth/callback", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := kindFixtureTarget{Context: "kind-probe", auth: "http://127.0.0.1:21083"}
			err := target.validateCluster(func(args ...string) (string, error) {
				query := strings.Join(args, " ")
				switch {
				case strings.HasPrefix(query, "config view"):
					return "https://127.0.0.1:6443", nil
				case strings.Contains(query, "configmap real-api-kind-setup"):
					return "make real-api-stack", nil
				case strings.Contains(query, "metadata.name=workflow-worker"):
					return "fixture-namespace", nil
				case strings.Contains(query, "configmap workflow-config"):
					return "true", nil
				case strings.Contains(query, "deployment workflow-worker"):
					return "1/1", nil
				case strings.Contains(query, "deployment auth"):
					return tc.callback, nil
				case strings.Contains(query, "namespace kube-system"):
					return "cluster-uid", nil
				default:
					t.Fatalf("unexpected query %q", query)
					return "", nil
				}
			})
			if (err != nil) != tc.wantError || err != nil && !strings.Contains(err.Error(), "auth callback does not match") {
				t.Fatalf("callback validation error = %v, want error %t", err, tc.wantError)
			}
		})
	}
}

func TestKindFixtureRejectsAnAuthPortBelongingToAnotherKind(t *testing.T) {
	t.Parallel()
	target := kindFixtureTarget{Context: "kind-probe", auth: "http://localhost:21083"}
	err := target.validateCluster(func(args ...string) (string, error) {
		query := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(query, "config view"):
			return "https://127.0.0.1:6443", nil
		case strings.Contains(query, "configmap real-api-kind-setup"):
			return "make real-api-stack", nil
		case strings.Contains(query, "metadata.name=workflow-worker"):
			return "fixture-namespace", nil
		case strings.Contains(query, "configmap workflow-config"):
			return "true", nil
		case strings.Contains(query, "deployment workflow-worker"):
			return "1/1", nil
		case strings.Contains(query, "deployment auth"):
			return "http://localhost:18083/v1/regions/global/auth/callback", nil
		default:
			t.Fatalf("queried %q after the mismatched auth port", query)
			return "", nil
		}
	})
	if err == nil || !strings.Contains(err.Error(), "auth callback does not match") {
		t.Fatalf("target error = %v, want the mismatched port guard to refuse it", err)
	}
}

func TestKindFixtureRejectsAnExternalMockRedirect(t *testing.T) {
	t.Parallel()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"authorizationUrl":"http://mock.invalid/fixture-login"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer auth.Close()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://192.0.2.8:21083/no-request", http.StatusFound)
	}))
	defer mock.Close()
	h := newKindFixtureHTTP()
	err := h.signin(t.Context(), kindFixtureTarget{auth: auth.URL, mock: mock.URL})
	if err == nil || !strings.Contains(err.Error(), "non-loopback redirect") || h.token != "" {
		t.Fatalf("sign-in error = %v, want the network guard to refuse the redirect", err)
	}
}

func TestKindFixtureRefusesCleanupFromAnotherStackOrInventory(t *testing.T) {
	t.Parallel()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("tag") != kindFixtureTag+"=1234abcd" {
			t.Errorf("fixture sent unexpected request %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"servers":[{"id":"server-sibling","displayName":"another-server","tags":{"tf-kind-pipeline-fixture":"1234abcd"}}]}`)); err != nil {
			t.Error(err)
		}
	}))
	defer gateway.Close()
	target := kindFixtureTarget{Gateway: gateway.URL, Context: "kind-a", Region: "local", Project: "fixture-project", UID: "a"}
	f := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{Target: target, Seed: "1234abcd"}}
	target.UID = "replacement"
	if err := f.sameStack(target); err == nil {
		t.Fatal("accepted a manifest from the previous Kubernetes cluster")
	}
	if _, err := f.servers(t.Context()); err == nil || !strings.Contains(err.Error(), "outside the fixture") {
		t.Fatalf("inventory error = %v, want the fixture ownership check to refuse the listing", err)
	}
}

type fixtureRoundTrip func(*http.Request) (*http.Response, error)

func (f fixtureRoundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestManifestFixtureRemovalUsesOnlyItsSeed(t *testing.T) {
	for _, seed := range []string{"11111111", "22222222"} {
		t.Run(seed, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const region = "/v1/regions/local"
				var deleted []string
				wire := fixtureRoundTrip(func(req *http.Request) (*http.Response, error) {
					reply := httptest.NewRecorder()
					switch {
					case req.Method == http.MethodDelete:
						deleted = append(deleted, req.URL.Path)
						reply.WriteHeader(http.StatusNoContent)
					case req.URL.Path == region+"/infrastructure/servers":
						if tag := req.URL.Query().Get("tag"); tag != kindFixtureTag+"="+seed {
							t.Errorf("server list tag = %q, want seed %s", tag, seed)
						}
						fmt.Fprintf(reply, `{"servers":[{"id":"s-%s","displayName":"pipeline-fixture-%s-0-0","tags":{"%s":"%s"}}]}`,
							seed, seed, kindFixtureTag, seed)
					default:
						reply.WriteHeader(http.StatusNotFound)
					}
					return reply.Result(), nil
				})
				f := kindPipelineFixture{
					kindFixtureHTTP: kindFixtureHTTP{client: &http.Client{Transport: wire}},
					kindPipelineManifest: kindPipelineManifest{
						Target: kindFixtureTarget{Gateway: "http://localhost:14000", Region: "local"},
						Seed:   seed,
					},
					out: io.Discard,
				}
				if err := f.remove(t.Context(), false); err != nil {
					t.Fatal(err)
				}
				want := []string{
					region + "/compute/cluster-types/ct-deep-e2e-" + seed,
					region + "/networking/address-pools/pool-deep-e2e-" + seed,
					region + "/infrastructure/servers/s-" + seed,
					region + "/infrastructure/machine-types/mt-deep-e2e-" + seed + "-control-plane",
					region + "/infrastructure/machine-types/mt-deep-e2e-" + seed + "-cpu-worker",
					region + "/infrastructure/machine-types/mt-deep-e2e-" + seed + "-gpu-worker",
				}
				if !slices.Equal(deleted, want) {
					t.Errorf("deleted %v, want %v", deleted, want)
				}
			})
		})
	}
}

func TestKindFixtureUsesAnAlreadyAvailableCatalogVersion(t *testing.T) {
	t.Parallel()
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("status") != kindFixtureAvailable {
			t.Errorf("unexpected catalog request %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write([]byte(`{"versions":[{"versionId":"first","status":"available"},{"versionId":"second","status":"available"}]}`)); err != nil {
			t.Error(err)
		}
	}))
	defer gateway.Close()
	fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
		Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: "1234abcd",
	}}
	if err := fixture.ensureClusterTypeVersions(t.Context(), 1); err != nil {
		t.Fatal(err)
	}
}

func TestKindFixtureMachineTypeSelectorsMatchServerTags(t *testing.T) {
	t.Parallel()
	var selectorTags map[string][]string
	var serverTags map[string]string
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/regions/local/infrastructure/machine-types":
			var body struct {
				Selector struct {
					Tags map[string][]string `json:"tags"`
				} `json:"selector"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding machine-type create: %v", err)
			}
			selectorTags = body.Selector.Tags
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/regions/local/infrastructure/servers":
			var body struct {
				Tags map[string]string `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decoding server create: %v", err)
			}
			serverTags = body.Tags
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gateway.Close()
	fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
		Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: "1234abcd",
	}}
	if err := fixture.publish(t.Context()); err == nil {
		t.Fatal("publish accepted the intentionally refused server")
	}
	for key, want := range map[string]string{kindFixtureTag: fixture.Seed, kindFixtureRunTag: fixture.runNonce} {
		if got := selectorTags[key]; want == "" || len(got) != 1 || got[0] != want || serverTags[key] != want {
			t.Errorf("%s: selector tags = %v, server tag = %q, want exactly %q on both", key, got, serverTags[key], want)
		}
	}
	for key, values := range selectorTags {
		matched := false
		for _, value := range values {
			matched = matched || serverTags[key] == value
		}
		if !matched {
			t.Errorf("selector tag %q=%v matches no server tag in %v", key, values, serverTags)
		}
	}
}

func TestKindFixtureCleansUpOnlyCreatedMachineTypes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                     string
		status                                   int
		cancelOnPost, ownedOnRead                bool
		currentRunOnRead, wantLookup, wantDelete bool
	}{
		{name: "conflict with a preexisting type", status: http.StatusConflict, ownedOnRead: true},
		{name: "ambiguous write created an owned type", status: http.StatusInternalServerError, ownedOnRead: true, currentRunOnRead: true, wantLookup: true, wantDelete: true},
		{name: "canceled write created an owned type", status: http.StatusInternalServerError, cancelOnPost: true, ownedOnRead: true, currentRunOnRead: true, wantLookup: true, wantDelete: true},
		{name: "ambiguous write found an earlier same-seed type", status: http.StatusInternalServerError, ownedOnRead: true, wantLookup: true},
		{name: "ambiguous write found another fixture's type", status: http.StatusInternalServerError, wantLookup: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const seed = "1234abcd"
			machineType := "/v1/regions/local/infrastructure/machine-types/mt-deep-e2e-" + seed + "-control-plane"
			deleted := false
			confirmed := false
			runNonce := ""
			var machineTypeDeletes []string
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/v1/regions/local/infrastructure/machine-types":
					var body struct {
						Selector struct {
							Tags map[string][]string `json:"tags"`
						} `json:"selector"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decoding machine-type create: %v", err)
					}
					if values := body.Selector.Tags["tf-kind-pipeline-fixture-run"]; len(values) == 1 {
						runNonce = values[0]
					}
					if tc.cancelOnPost {
						cancel()
					}
					w.WriteHeader(tc.status)
				case r.Method == http.MethodGet && r.URL.Path == machineType && !deleted:
					confirmed = true
					seedTag := "different"
					if tc.ownedOnRead {
						seedTag = seed
					}
					tags := map[string][]string{kindFixtureTag: {seedTag}}
					if tc.currentRunOnRead {
						tags["tf-kind-pipeline-fixture-run"] = []string{runNonce}
					}
					if encodeErr := json.NewEncoder(w).Encode(map[string]any{
						"name": "mt-deep-e2e-1234abcd-control-plane", "selector": map[string]any{"tags": tags},
					}); encodeErr != nil {
						t.Errorf("writing test response: %v", encodeErr)
					}
				case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1/regions/local/infrastructure/machine-types/"):
					machineTypeDeletes = append(machineTypeDeletes, r.URL.Path)
					if r.URL.Path == machineType {
						deleted = true
					}
					w.WriteHeader(http.StatusAccepted)
				case r.Method == http.MethodGet && r.URL.Path == "/v1/regions/local/infrastructure/servers":
					if _, writeErr := w.Write([]byte(`{"servers":[]}`)); writeErr != nil {
						t.Errorf("writing test response: %v", writeErr)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer gateway.Close()
			fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
				Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: seed,
			}}
			if err := fixture.publish(ctx); err == nil {
				t.Fatal("publish accepted the refused machine type")
			}
			if err := fixture.remove(t.Context(), true); err != nil {
				t.Fatalf("cleanup returned %v", err)
			}
			if confirmed != tc.wantLookup {
				t.Errorf("ownership lookup = %t, want %t", confirmed, tc.wantLookup)
			}
			if tc.wantDelete {
				if len(machineTypeDeletes) != 1 || machineTypeDeletes[0] != machineType {
					t.Fatalf("deletes = %v, want only %s", machineTypeDeletes, machineType)
				}
			} else if len(machineTypeDeletes) != 0 {
				t.Fatalf("cleanup deleted uncreated machine types: %v", machineTypeDeletes)
			}
		})
	}
}

func TestKindFixtureConfirmsDeletesAndReportsRetainedTypes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		deferRetention bool
	}{
		{name: "automatic cleanup", deferRetention: true},
		{name: "explicit cleanup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			type observed struct{ method, path string }
			requests := make(chan observed, 8)
			const region = "/v1/regions/local"
			const clusterType = region + "/compute/cluster-types/ct-deep-e2e-1234abcd"
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests <- observed{r.Method, r.URL.Path}
				switch {
				case r.Method == http.MethodDelete && r.URL.Path == clusterType:
					w.WriteHeader(http.StatusAccepted)
				case r.URL.Path == region+"/infrastructure/servers" && r.Method == http.MethodGet:
					w.WriteHeader(http.StatusOK)
					if _, err := w.Write([]byte(`{"servers":[]}`)); err != nil {
						t.Error(err)
					}
				case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "-gpu-worker"):
					w.WriteHeader(http.StatusConflict)
					if _, err := w.Write([]byte(`{"error":{"message":"referenced by one or more reservations"}}`)); err != nil {
						t.Error(err)
					}
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer gateway.Close()
			var log bytes.Buffer
			fixture := kindPipelineFixture{
				kindFixtureHTTP: newKindFixtureHTTP(),
				kindPipelineManifest: kindPipelineManifest{
					Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"},
					Seed:   "1234abcd",
				},
				out: &log,
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			err := fixture.remove(ctx, tc.deferRetention)
			if len(requests) < 2 {
				t.Fatalf("cleanup made fewer than two requests: %v", err)
			}
			first, second := <-requests, <-requests
			if first != (observed{http.MethodDelete, clusterType}) || second != (observed{http.MethodGet, clusterType}) {
				t.Fatalf("first cleanup requests = %v and %v, want DELETE followed by GET of the cluster type", first, second)
			}
			if tc.deferRetention {
				if err != nil || !strings.Contains(log.String(), "Keep the manifest for cleanup.") {
					t.Fatalf("automatic cleanup = %v, %q, want deferred retention", err, log.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), "while its reservation history exists") {
				t.Fatalf("explicit cleanup = %v, want a retained type error", err)
			}
		})
	}
}

func TestKindFixtureAuthCallbackMatchesOnlyTheCanonicalPath(t *testing.T) {
	const expected = "http://localhost:8083"
	for _, tc := range []struct {
		name, callback string
		want           bool
	}{
		{"canonical", "http://localhost:8083/v1/regions/global/auth/callback", true},
		{"loopback alias", "http://127.0.0.1:8083/v1/regions/global/auth/callback", true},
		{"escaped separator", "http://localhost:8083/v1/regions/global/auth%2Fcallback", false},
		{"different path", "http://localhost:8083/v1/regions/global/auth/complete", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := kindFixtureAuthCallbackMatches(expected, tc.callback); got != tc.want {
				t.Errorf("callback %q matched = %t, want %t", tc.callback, got, tc.want)
			}
		})
	}
}

func TestKindFixtureSigninAcceptsBothCallbackDeliveryModes(t *testing.T) {
	t.Parallel()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(`{"authorizationUrl":"http://mock.invalid/fixture-login"}`)); err != nil {
			t.Error(err)
		}
	}))
	defer auth.Close()
	for _, tc := range []struct{ name, callback, token string }{
		{"fragment", "?access_token=query#access_token=fragment", "fragment"},
		{"query", "?access_token=query", "query"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "http://localhost:8083/auth/complete"+tc.callback, http.StatusFound)
			}))
			defer mock.Close()
			client := newKindFixtureHTTP()
			if err := client.signin(t.Context(), kindFixtureTarget{auth: auth.URL, mock: mock.URL}); err != nil || client.token != tc.token {
				t.Fatalf("sign-in result = %q, %v, want %q", client.token, err, tc.token)
			}
		})
	}
}

func TestKindSigninLoopbackAlias(t *testing.T) {
	t.Parallel()
	const auth = "http://127.0.0.1:21083"
	const alias = "http://localhost:21083/v1/regions/global/auth/callback?code=fixture"
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, alias, http.StatusFound)
	}))
	t.Cleanup(mock.Close)
	h := newKindFixtureHTTP()
	next, _, err := h.signinStep(t.Context(), kindFixtureTarget{auth: auth, mock: mock.URL}, mock.URL)
	if want := auth + "/v1/regions/global/auth/callback?code=fixture"; err != nil || next != want {
		t.Fatalf("next = %q, err = %v, want %q", next, err, want)
	}
}

func TestKindCapacityRejectsMalformedSuccessfulInventory(t *testing.T) {
	for _, body := range []string{`{"servers":null}`, `{}`} {
		t.Run(body, func(t *testing.T) {
			reads := 0
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				reads++
				if _, writeErr := w.Write([]byte(body)); writeErr != nil {
					t.Errorf("writing test response: %v", writeErr)
				}
			}))
			defer gateway.Close()
			fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
				Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: "1234abcd",
			}}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := fixture.waitServers(ctx); err == nil || !strings.Contains(err.Error(), "servers") {
				t.Fatalf("capacity polling returned %v, want a server-list error", err)
			}
			if reads != 1 {
				t.Fatalf("malformed successful inventory caused %d reads, want 1", reads)
			}
		})
	}
}

func TestKindCapacityRetriesTemporaryReadFailure(t *testing.T) {
	t.Parallel()
	const seed = "1234abcd"
	reads := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if reads == 1 {
			http.Error(w, "temporary", http.StatusServiceUnavailable)
			return
		}
		servers := make([]map[string]any, 6)
		for i := range servers {
			servers[i] = map[string]any{
				"id": fmt.Sprintf("server-%d", i), "displayName": fmt.Sprintf("pipeline-fixture-%s-%d", seed, i),
				"tags": map[string]string{kindFixtureTag: seed}, "currentState": "available", "targetState": "available",
			}
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"servers": servers}); err != nil {
			t.Error(err)
		}
	}))
	defer gateway.Close()
	fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
		Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: seed,
	}}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := fixture.waitServers(ctx); err != nil || reads != 2 {
		t.Fatalf("capacity polling returned %v after %d reads, want success after two", err, reads)
	}
}

func TestKindCapacityRefusesUnownedInventoryImmediately(t *testing.T) {
	t.Parallel()
	reads := 0
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads++
		if err := json.NewEncoder(w).Encode(map[string]any{"servers": []map[string]any{{
			"id": "server-other", "displayName": "another-server", "tags": map[string]string{kindFixtureTag: "1234abcd"},
		}}}); err != nil {
			t.Error(err)
		}
	}))
	defer gateway.Close()
	fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
		Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: "1234abcd",
	}}
	err := fixture.waitServers(t.Context())
	if err == nil || !strings.Contains(err.Error(), "outside the fixture") || reads != 1 {
		t.Fatalf("capacity polling returned %v after %d reads, want immediate ownership refusal", err, reads)
	}
}

func TestKindCapacityRequiresEveryHostToBeClaimable(t *testing.T) {
	t.Parallel()
	const seed = "1234abcd"
	for _, test := range []struct {
		name  string
		count int
		last  map[string]string
		want  bool
	}{
		{"claim still attached", 6, map[string]string{"reservationId": "held"}, false},
		{"release in progress", 6, map[string]string{"transitionState": "releasing"}, false},
		{"target changes", 6, map[string]string{"targetState": "reserved"}, false},
		{"host missing", 5, nil, false},
		{"all hosts available", 6, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			servers := make([]map[string]any, test.count)
			for i := range servers {
				servers[i] = map[string]any{
					"id": fmt.Sprintf("server-%d", i), "displayName": fmt.Sprintf("pipeline-fixture-%s-%d", seed, i),
					"tags": map[string]string{kindFixtureTag: seed}, "currentState": "available", "targetState": "available",
				}
			}
			for key, value := range test.last {
				servers[len(servers)-1][key] = value
			}
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode(map[string]any{"servers": servers}); err != nil {
					t.Error(err)
				}
			}))
			defer gateway.Close()
			fixture := kindPipelineFixture{kindFixtureHTTP: newKindFixtureHTTP(), kindPipelineManifest: kindPipelineManifest{
				Target: kindFixtureTarget{Gateway: gateway.URL, Region: "local"}, Seed: seed,
			}}
			ready, err := fixture.serversReady(t.Context())
			if err != nil || ready != test.want {
				t.Fatalf("capacity readiness = %t, %v, want %t", ready, err, test.want)
			}
		})
	}
}

func TestKindSigninTriesAgainAfterADroppedConnection(t *testing.T) {
	t.Parallel()
	mock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://localhost:8083/auth/complete?access_token=token", http.StatusFound)
	}))
	defer mock.Close()
	for _, tc := range []struct {
		name  string
		first func(http.ResponseWriter)
		tries int
		want  bool
	}{
		{"dropped", func(w http.ResponseWriter) {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				err = conn.Close()
			}
			if err != nil {
				t.Errorf("dropping the connection: %v", err)
			}
		}, 2, true},
		{"refused", func(w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }, 1, false},
	} {
		tries := 0
		auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if tries++; tries == 1 {
				tc.first(w)
				return
			}
			if _, err := w.Write([]byte(`{"authorizationUrl":"http://mock.invalid/fixture-login"}`)); err != nil {
				t.Error(err)
			}
		}))
		h := newKindFixtureHTTP()
		err := h.signin(t.Context(), kindFixtureTarget{auth: auth.URL, mock: mock.URL})
		auth.Close()
		if (err == nil) != tc.want || tries != tc.tries {
			t.Errorf("%s: %v after %d tries, want signed in %t after %d", tc.name, err, tries, tc.want, tc.tries)
		}
	}
}
