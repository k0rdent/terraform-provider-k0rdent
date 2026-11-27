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
	outcomeToken      = "create-outcome-token"
	keepCreate        = "  on_create_timeout = \"keep\"\n"
	clusterCollection = "/v1/regions/us-texas-1/projects/demo/compute/clusters"
)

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

func TestAccClusterCreateReadbackFailure(t *testing.T) {
	t.Parallel()
	for _, keep := range []bool{false, true} {
		t.Run(fmt.Sprint(keep), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("acc-create-late-failed-%t", keep)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var active atomic.Int32
			proxyCluster(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
					if row["state"] == "active" && active.Add(1) >= 2 {
						row["state"] = "failed"
						row["stateReason"] = "INSUFFICIENT_CAPACITY"
						row["stateMessage"] = "failed between settled wait and readback"
					}
					return http.StatusOK
				})
			})
			settings := ""
			wantDiag := "Error: The cluster did not become active"
			if keep {
				settings = keepCreate + activeClusterPostcondition
				wantDiag = "Error: Resource postcondition failed"
			}
			c.write(createOutcomeConfig(name, name, settings))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || strings.Count(out, "Error:") != 1 {
				t.Fatalf("late failure exited %d, want 1 with one error:\n%s", code, out)
			}
			mustSay(t, "late failure", out, wantDiag, "INSUFFICIENT_CAPACITY", "failed between settled wait and readback")
			if keep {
				mustSay(t, "kept late failure", out, "Warning: The platform failed the cluster create")
			}
			assertCreateOutcome(t, c, name, "failed", !keep)
			if _, marked := c.privateState(clusterType + ".test")["failed_create"]; marked {
				t.Fatal("the cluster that already read active got a failed-create mark")
			}
		})
	}
}

func TestAccKeptCreateCannotConfirmReadiness(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, display, last   string
		status                int
		readback, accepted504 bool
	}{
		{"wait-error", neverSettles, "creating", http.StatusForbidden, false, false},
		{"wait-missing", neverSettles, "creating", http.StatusNotFound, false, false},
		{"unconfirmed-timeout", neverSettles, "creating", http.StatusForbidden, false, true},
		{"readback-error", "readback", "", http.StatusForbidden, true, false},
		{"readback-missing", "readback", "", http.StatusNotFound, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-keep-" + tc.name
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var seen atomic.Int32
			var fault atomic.Bool
			proxyCluster(t, c, func(resp *http.Response) error {
				if tc.accepted504 && resp.StatusCode == http.StatusCreated && resp.Request.URL.Path == clusterCollection {
					defer resp.Body.Close()
					return rewriteResponse(resp, http.StatusGatewayTimeout, map[string]any{"error": map[string]any{
						"code": 504, "message": "deadline exceeded", "reason": "DEADLINE_EXCEEDED",
						"details": []any{map[string]any{"metadata": map[string]any{"clusterId": name}}},
					}})
				}
				return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
					if (row["state"] == "active") == tc.readback && seen.Add(1) >= 2 && fault.CompareAndSwap(false, true) {
						row["message"] = "fixture read failure"
						return tc.status
					}
					return http.StatusOK
				})
			})
			c.write(createOutcomeConfig(name, tc.display, keepCreate+activeClusterPostcondition))
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || !fault.Load() || strings.Count(out, "Error:") != 1 {
				t.Fatalf("create exit = %d, fault injected = %t:\n%s", code, fault.Load(), out)
			}
			mustSay(t, "kept create with uncertain readiness", out,
				"Warning: Could not confirm the cluster after create", "Error: Resource postcondition failed")
			if tc.accepted504 {
				mustSay(t, "persisted create with a 504", out, "its workflow was slow to start")
			}
			uid := assertCreateOutcome(t, c, name, tc.last, false)
			c.write(createOutcomeConfig(name, tc.display, keepCreate+"  adopt_only = true\n"))
			unchanged := clusterWrites(t, clusterAPIPath(name))
			adoptPlan(t, c, uid)
			if out, ok := c.run("apply", "adopt.tfplan"); !ok {
				t.Fatalf("adopt apply failed:\n%s", out)
			}
			unchanged("adopt")
			if out, ok := c.run("destroy", "-auto-approve"); !ok {
				t.Fatalf("destroy after adopt failed:\n%s", out)
			}
		})
	}
}

func adoptPlan(t *testing.T, c *cliRun, uid string) {
	t.Helper()
	out, code := c.runCode("plan", "-out=adopt.tfplan")
	if code != 0 || strings.Contains(out, "to destroy") && !strings.Contains(out, "0 to destroy.") {
		t.Fatalf("adopt plan for %s exited %d or planned a destroy:\n%s", uid, code, out)
	}
}

func assertCreateOutcome(t *testing.T, c *cliRun, name, state string, tainted bool) string {
	t.Helper()
	addr := clusterType + ".test"
	uid := fakeUID(t, clusterAPIPath(name))
	if got := c.cliInstance(addr); got.Attributes.UID != uid || c.heldUID(addr) != uid ||
		got.Attributes.State != state || (got.Status == "tainted") != tainted {
		t.Fatalf("create state = %+v, want UID %s, state %q, taint %t", got, uid, state, tainted)
	}
	return uid
}

func TestAccKeptCreateRefusesBeforeAcceptance(t *testing.T) {
	t.Parallel()
	const name = "acc-keep-before-acceptance"
	c := newCLIRun(t)
	c.write(strings.Replace(createOutcomeConfig(name, name, keepCreate), `"gpu-workers"`, `"nonexistent-pool"`, 1))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("unaccepted create exited %d:\n%s", code, out)
	}
	mustSay(t, "unaccepted create", out, "nonexistent-pool")
	requireNoManagedState(t, c)
}

func TestAccFailedTokenMatchRequiresKeepBeforeRecording(t *testing.T) {
	t.Parallel()
	const name = "acc-claim-preexisting-failed"
	c := newCLIRun(t)
	path := clusterAPIPath(name)
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	if err := postFake(clusterCollection, fmt.Sprintf(
		`{"id":%q,"clusterType":%q,"displayName":%q,"nodePools":[{"id":"gpu-workers","nodeCount":2}],"tags":{%q:%q}}`,
		name, clusterTypeRef, createFails, createTokenKey, outcomeToken)); err != nil {
		t.Fatal(err)
	}
	awaitFakeState(t, path, "failed")
	unchanged := clusterWrites(t, path)
	c.write(createOutcomeConfig(name, createFails, ""))
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("failed token claim exited %d:\n%s", code, out)
	}
	mustSay(t, "failed token claim", out, `adopt_only = true`, `on_create_timeout = "keep"`)
	requireNoManagedState(t, c)
	c.write(createOutcomeConfig(name, createFails, keepCreate))
	if out, ok := c.run("apply", "-auto-approve"); !ok {
		t.Fatalf("kept claim failed:\n%s", out)
	}
	assertCreateOutcome(t, c, name, "failed", false)
	if out, code := c.runCode("plan"); code != 0 || !strings.Contains(out, "0 to add, 1 to change, 0 to destroy") {
		t.Fatalf("kept token match didn't plan an in-place wait:\n%s", out)
	}
	unchanged("failed token claim")
}
