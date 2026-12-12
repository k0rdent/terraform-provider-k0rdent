package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
			_, err := readKindFixtureTarget(env{"K0RDENT_ENDPOINT": tc.gateway, "REAL_API_KUBE_CONTEXT": tc.kube,
				"K0RDENT_REGION": "local", "K0RDENT_PROJECT": "fixture-project"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("target error = %v, want %s", err, tc.want)
			}
		})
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
	if err := fixture.ensureClusterTypeVersion(t.Context()); err != nil {
		t.Fatal(err)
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
