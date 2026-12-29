package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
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
	proxyClusterRequestsTo(t, c, endpoint, modify, intercept)
}

func proxyClusterRequestsTo(t *testing.T, c *cliRun, upstreamURL string, modify func(*http.Response) error, intercept func(http.ResponseWriter, *http.Request) bool) {
	t.Helper()
	upstream, err := url.Parse(upstreamURL)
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
	fakeOnly(t, "it edits the fake's post-create readbacks")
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
			var original string
			var noWrites func(string)
			if adopting {
				original = seedCluster(t, clusterCollection, name, display, outcomeToken, "active")
				noWrites = clusterWrites(t, path)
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
					} else if armed.Load() && adopting {
						if seen.Add(1) == 2 && row["uid"] == original && row["state"] == "active" {
							injected.Store(true)
							return injectReadFault(row, tc.fault)
						}
					} else if armed.Load() && (row["state"] == "active") == tc.readback && seen.Add(1) == 2 {
						injected.Store(true)
						return injectReadFault(row, tc.fault)
					}
					return http.StatusOK
				})
			})
			settings := keepCreate + activeClusterPostcondition
			const wantCode = 1
			// Another UID in the final readback is the identity error even
			// under keep. With the configured create token, no row is
			// recorded, and the next apply claims the cluster by that token.
			otherUID := tc.fault == "other-uid"
			// A 504 response doesn't confirm that this request created the cluster. The
			// provider treats recovery as a takeover and saves no row if it can't read the
			// cluster.
			unconfirmed := tc.name == "accepted-504"
			wantErrors := 1
			if unconfirmed {
				wantErrors = 2
			}
			if adopting {
				settings = keepCreate + "  adopt_only = true\n"
			}
			c.write(createOutcomeConfig(name, display, settings))
			planned := c.must("plan", "-out=create.tfplan")
			if adopting {
				plan := parsePlan(t, c.must("show", "-json", "create.tfplan"))
				requireAdoptionPlan(t, planned, pipelineManagedChanges(plan)[0], false, original)
				requireNoManagedState(t, c)
			}
			armed.Store(true)
			out, code := c.runCode("apply", "create.tfplan")
			armed.Store(false)
			if adopting && seen.Load() != 2 {
				t.Fatalf("adoption apply made %d successful cluster reads, want two reads", seen.Load())
			}
			if code != wantCode || !injected.Load() || strings.Count(out, "Error:") != wantErrors {
				t.Fatalf("create exit = %d, want %d, fault injected = %t:\n%s", code, wantCode, injected.Load(), out)
			}
			if adopting {
				noWrites("the unverified adoption")
			} else if unconfirmed {
				mustSay(t, "accepted 504", out, "its workflow was slow to start", "403 Forbidden",
					"Could not finish taking over the cluster", "Apply again with the same create token")
			} else if otherUID {
				mustSay(t, "identity error", out, "Error: Could not confirm the cluster's identity", "state records no cluster")
				mustNotSay(t, "identity error", out, "Warning: Could not confirm the cluster after create", "terraform untaint")
			} else {
				mustSay(t, "kept create", out, "Warning: Could not confirm the cluster after create")
				mustSay(t, "kept create", out, "Error: Resource postcondition failed")
			}
			if strings.HasSuffix(tc.fault, "-uid") {
				message := "The create request was sent"
				if adopting {
					message = "Nothing was written"
				}
				mustSay(t, "identity readback", out, "Could not confirm the cluster's identity", message)
				mustNotSay(t, "identity readback", out, "The platform failed the cluster create")
			}
			if otherUID || unconfirmed || adopting {
				requireNoManagedState(t, c)
				if adopting {
					c.write(createOutcomeConfig(name, display, keepCreate+activeClusterPostcondition))
				}
				claimAfterRejectedReadback(t, c, path)
				return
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
			out = c.must("plan", "-out=resume.tfplan")
			mustNotSay(t, "resume plan", out, "must be replaced")
			c.must("apply", "resume.tfplan")
			assertClusterInstance(t, c, uid, "active", false)
			unchanged("resume")
		})
	}
}

// claimAfterRejectedReadback runs the next plain plan and apply after a
// rejected readback left no row. The plan creates, and the apply claims the
// same cluster by its create token. It sends no writes and records the original
// UID and `active` status, confirming that the cluster wasn't replaced.
func claimAfterRejectedReadback(t *testing.T, c *cliRun, path string) {
	t.Helper()
	uid := fakeUID(t, path)
	unchanged := clusterWrites(t, path)
	out := c.must("plan", "-out=claim.tfplan")
	mustSay(t, "claim plan", out, "1 to add, 0 to change, 0 to destroy")
	c.must("apply", "claim.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	unchanged("claim")
	if after := fakeUID(t, path); after != uid {
		t.Errorf("the claim left cluster UID %q, want the same %q", after, uid)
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

func TestAccCluster_CancelSettlesDuringCreateRecovery(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it cancels a create during recovery through the fake's harness")
	if runtime.GOOS == "windows" {
		skipTest(t, "the interrupted apply uses SIGTERM")
	}
	for _, tc := range []struct {
		timing string
		kept   bool
	}{
		{"before-recovery", false}, {"during-recovery", false}, {"during-recovery-with-change", false},
		{"before-recovery", true}, {"during-recovery", true},
	} {
		timing, name, policy := tc.timing, "acc-create-cancel-"+tc.timing, keepCreate
		if tc.kept {
			name, policy = name+"-kept", policy+"  on_failed = \"keep\"\n"
		}
		t.Run(strings.TrimPrefix(name, "acc-create-cancel-"), func(t *testing.T) {
			t.Parallel()
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })

			recorder := newPipelineRecorder(t, endpoint)
			c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
			c.write(createOutcomeConfig(name, createsSlowly, policy))
			killCreateWhen(t, c, func(context.Context) bool {
				return observedClusterCreatePoll(recorder.snapshot(), path)
			}, syscall.SIGTERM)
			uid := assertCreateOutcome(t, c, name, "creating", false)

			status, body, err := readFake(path)
			var row struct {
				Operation struct{ ExecutionID string }
			}
			if err != nil || status != http.StatusOK || json.Unmarshal(body, &row) != nil || row.Operation.ExecutionID == "" {
				t.Fatalf("read the creating operation: HTTP %d, %v", status, err)
			}
			cancel := func() error {
				return postFake(path+"/cancel", fmt.Sprintf(`{"executionId":%q}`, row.Operation.ExecutionID))
			}
			var patched atomic.Bool
			if timing == "before-recovery" {
				if err := cancel(); err != nil {
					t.Fatal(err)
				}
				awaitFakeState(t, path, "failed")
			} else {
				var firstRead atomic.Bool
				proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method == http.MethodPatch && req.URL.Path == path {
						patched.Store(true)
					}
					if req.Method == http.MethodGet && req.URL.Path == path && firstRead.CompareAndSwap(false, true) {
						if err := cancel(); err != nil {
							t.Error(err)
							http.Error(w, "fake cancel failed", http.StatusBadGateway)
							return true
						}
					}
					return false
				})
			}
			if timing == "during-recovery-with-change" {
				c.write(createOutcomeConfig(name, "a new display name", policy))
			}

			out := c.must("plan", "-out=recovery.tfplan")
			if timing == "before-recovery" && !tc.kept {
				mustSay(t, "the plan after the cancel", out, "1 to add, 0 to change, 1 to destroy", "after its create failed", uid)
				return
			}
			if timing != "before-recovery" {
				mustSay(t, "recovery plan", out, "0 to add, 1 to change, 0 to destroy")
			}
			out, code := c.runCode("apply", "recovery.tfplan")
			checkFakeStateNow(t, name, "failed")
			if got := fakeUID(t, path); got != uid {
				t.Fatalf("recovery replaced UID %q with %q", uid, got)
			}
			if timing == "during-recovery-with-change" {
				if code != 1 || patched.Load() {
					t.Fatalf("applying a change while create was cancelled exited %d, sent PATCH %t:\n%s", code, patched.Load(), out)
				}
				mustSay(t, "interrupted recovery with a change", out, "CANCELLED")
				return
			}
			if !tc.kept {
				if code != 1 {
					t.Fatalf("recovery of a cancelled create exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "recovery apply", out, "Error: The platform failed the cluster create", "CANCELLED")
				assertClusterInstance(t, c, uid, "failed", false)
				mustSay(t, "the plan after it", c.must("plan"), "1 to add, 0 to change, 1 to destroy", uid)
				return
			}
			if code != 0 {
				t.Fatalf("recovery of the same cancelled cluster exited %d:\n%s", code, out)
			}
			if timing == "during-recovery" {
				mustSay(t, "recovery apply", out, "The cluster create was cancelled")
			}
			assertClusterInstance(t, c, uid, "failed", false)
			c.must("plan", "-detailed-exitcode")
		})
	}
}
