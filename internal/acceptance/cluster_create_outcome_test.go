package acceptance

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

const (
	outcomeToken = "create-outcome-token"
	keepCreate   = "  on_create_timeout = \"keep\"\n"
)

var clusterCollection = "/v1/regions/" + accRegion + "/projects/" + accProject + "/compute/clusters"

func createOutcomeConfig(name, display, extras string) string {
	return importedFailed(name, display, fmt.Sprintf("  create_token = %q\n", outcomeToken)+extras)
}

func proxyCluster(t *testing.T, c *cliRun, modify func(*http.Response) error) {
	t.Helper()
	proxyClusterRequests(t, c, modify, nil)
}

func proxyClusterRequests(t *testing.T, c *cliRun, modify func(*http.Response) error, intercept func(http.ResponseWriter, *http.Request) bool) {
	t.Helper()
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := &httputil.ReverseProxy{
		Rewrite:        func(req *httputil.ProxyRequest) { req.SetURL(upstream) },
		ModifyResponse: modify,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if intercept == nil || !intercept(w, req) {
			proxy.ServeHTTP(w, req)
		}
	}))
	t.Cleanup(server.Close)
	c.addEnv(provider.EnvVar("ENDPOINT"), server.URL)
}

func rewriteResponse(resp *http.Response, status int, body map[string]any) error {
	encoded, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp.StatusCode, resp.Status = status, fmt.Sprintf("%d %s", status, http.StatusText(status))
	resp.Body = io.NopCloser(bytes.NewReader(encoded))
	resp.ContentLength = int64(len(encoded))
	resp.Header.Set("Content-Length", fmt.Sprint(len(encoded)))
	return nil
}

func editClusterRead(resp *http.Response, path string, edit func(map[string]any) int) error {
	if resp.StatusCode != http.StatusOK || resp.Request.Method != http.MethodGet || resp.Request.URL.Path != path {
		return nil
	}
	original := resp.Body
	defer original.Close()
	var row map[string]any
	if err := json.NewDecoder(original).Decode(&row); err != nil {
		return err
	}
	return rewriteResponse(resp, edit(row), row)
}

func assertClusterInstance(t *testing.T, c *cliRun, uid, state string, tainted bool) {
	t.Helper()
	got := c.cliInstance(clusterType + ".test")
	if got.Attributes.UID != uid || got.Attributes.State != state || (got.Status == "tainted") != tainted {
		t.Fatalf("instance = %+v, want UID %q, state %q, taint %t", got, uid, state, tainted)
	}
}

func assertTaintedClusterUID(t *testing.T, c *cliRun, path string) {
	t.Helper()
	uid := fakeUID(t, path)
	if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid || got.Status != "tainted" {
		t.Fatalf("instance = %+v, want tainted UID %q", got, uid)
	}
}

func assertCreateOutcome(t *testing.T, c *cliRun, name, state string, tainted bool) string {
	t.Helper()
	uid := fakeUID(t, clusterAPIPath(name))
	assertClusterInstance(t, c, uid, state, tainted)
	return uid
}

func TestAccCluster_KeptCreateCannotConfirmReadiness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, fault string
		readback    bool
	}{
		{"wait-error", "forbidden", false},
		{"wait-missing", "404", false},
		{"accepted-504", "forbidden", false},
		{"readback-error", "forbidden", true},
		{"readback-missing", "404", true},
		{"readback-other-uid", "other-uid", true},
		{"readback-no-uid", "no-uid", true},
		{"adopt-readback-no-uid", "no-uid", true},
		{"resume-no-state", "forbidden", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-uncertain-" + tc.name
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			display, state := createsSlowly, "creating"
			if tc.readback {
				display, state = "readback", ""
			}
			adopting := tc.name == "adopt-readback-no-uid"
			readNumber := int32(2)
			if adopting {
				seedCluster(t, clusterCollection, name, display, outcomeToken, "active")
				readNumber = 4
			}
			var seen atomic.Int32
			var armed, injected, hideState atomic.Bool
			proxyCluster(t, c, func(resp *http.Response) error {
				if tc.name == "accepted-504" && resp.StatusCode == http.StatusCreated && resp.Request.URL.Path == clusterCollection {
					defer resp.Body.Close()
					return replaceCreateAnswerWith504(resp, name)
				}
				return editClusterRead(resp, path, func(row map[string]any) int {
					if hideState.Load() {
						delete(row, "state")
					} else if armed.Load() && (row["state"] == "active") == tc.readback && seen.Add(1) == readNumber {
						injected.Store(true)
						return injectReadFault(row, tc.fault)
					}
					return http.StatusOK
				})
			})
			settings := keepCreate + activeClusterPostcondition
			wantCode := 1
			if adopting {
				settings = keepCreate + "  adopt_only = true\n"
				wantCode = 0
			}
			c.write(createOutcomeConfig(name, display, settings))
			c.must("plan", "-out=create.tfplan")
			armed.Store(true)
			out, code := c.runCode("apply", "create.tfplan")
			if code != wantCode || !injected.Load() || strings.Count(out, "Error:") != wantCode {
				t.Fatalf("create exit = %d, want %d, fault injected = %t:\n%s", code, wantCode, injected.Load(), out)
			}
			mustSay(t, "kept create", out, "Warning: Could not confirm the cluster after create")
			if !adopting {
				mustSay(t, "kept create", out, "Error: Resource postcondition failed")
			}
			if tc.name == "accepted-504" {
				mustSay(t, "accepted 504", out, "its workflow was slow to start")
			}
			if strings.HasSuffix(tc.fault, "-uid") {
				message := "The create request was sent"
				if adopting {
					message = "Nothing was written"
				}
				mustSay(t, "identity readback", out, "Could not confirm the cluster's identity", message)
				mustNotSay(t, "identity readback", out, "The platform failed the cluster create")
			}
			uid := assertCreateOutcome(t, c, name, state, false)
			unchanged := clusterWrites(t, path)
			if tc.name == "resume-no-state" {
				hideState.Store(true)
				out = c.must("plan", "-out=uncertain.tfplan")
				mustSay(t, "resume plan with no lifecycle state", out, "0 to add, 1 to change, 0 to destroy")
				out, code = c.runCode("apply", "uncertain.tfplan")
				if code != 1 {
					t.Fatalf("resume without lifecycle state exited %d:\n%s", code, out)
				}
				mustSay(t, "unconfirmed resume", out, "Could not confirm the resumed cluster is ready", "Nothing was written")
				assertClusterInstance(t, c, uid, "", false)
				hideState.Store(false)
			}
			if adopting {
				c.write(createOutcomeConfig(name, display, keepCreate+activeClusterPostcondition))
			}
			out = c.must("plan", "-out=resume.tfplan")
			mustNotSay(t, "resume plan", out, "must be replaced")
			c.must("apply", "resume.tfplan")
			assertClusterInstance(t, c, uid, "active", false)
			unchanged("resume")
		})
	}
}

func replaceCreateAnswerWith504(resp *http.Response, name string) error {
	return rewriteResponse(resp, http.StatusGatewayTimeout, map[string]any{"error": map[string]any{
		"code": 504, "message": "deadline exceeded", "reason": "DEADLINE_EXCEEDED",
		"details": []any{map[string]any{"metadata": map[string]any{"clusterId": name}}},
	}})
}

func injectReadFault(row map[string]any, fault string) int {
	switch fault {
	case "forbidden":
		return http.StatusForbidden
	case "404":
		return http.StatusNotFound
	case "other-uid", "no-uid":
		row["state"], row["stateReason"] = "failed", "RESERVATION_FAILED"
		if fault == "other-uid" {
			row["uid"] = "00000000-0000-4000-8000-000000000123"
		} else {
			delete(row, "uid")
		}
	}
	return http.StatusOK
}

func TestAccCluster_KeptCreateRefusesBeforeAcceptance(t *testing.T) {
	t.Parallel()
	const name = "acc-keep-before-acceptance"
	c := newCLIRun(t)
	pools := strings.NewReplacer(`"control-plane" =`, `"control-plane"    =`, `"`+accWorkerPool+`"   =`, `"nonexistent-pool" =`)
	c.write(pools.Replace(createOutcomeConfig(name, name, keepCreate)))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("unaccepted create exited %d:\n%s", code, out)
	}
	mustSay(t, "unaccepted create", out, "nonexistent-pool")
	requireNoManagedState(t, c)
}
