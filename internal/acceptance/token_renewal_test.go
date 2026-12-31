package acceptance

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// A cluster create retries a temporary token outage while it waits. If the
// credential is refused, following the error's advice keeps the same cluster.
func TestAccCluster_CreateRenewsItsToken(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, mode := range []string{"blip", "refused"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-token-renewal-" + mode
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			creates := countRequests(t, http.MethodPost, clusterCollection)
			var creating atomic.Bool
			var failed atomic.Int32
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == clusterCollection && resp.StatusCode == http.StatusCreated {
					creating.Store(true)
				}
				return shortTokens(resp)
			}, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/auth/token") || !creating.Load() {
					return false
				}
				status := http.StatusServiceUnavailable
				if mode == "refused" {
					// An optional runtime-event read can ask first. Keep refusing
					// until the apply exits so the required cluster read fails too.
					failed.Add(1)
					status = http.StatusUnauthorized
				} else if !failed.CompareAndSwap(0, 1) {
					return false
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				if _, err := io.WriteString(w, `{"error":{"code":1,"message":"fixture: no token"}}`); err != nil {
					t.Errorf("answering the token request: %v", err)
				}
				return true
			})
			c.write(formatHCL(slowObject(clusterType, name, createsSlowly, "")))
			out, ok := c.run("apply", "-auto-approve")
			creating.Store(false)
			if n := failed.Load(); n == 0 || mode == "blip" && n != 1 {
				t.Fatalf("unexpected number of failed token renewals in %s: %d\n%s", mode, n, out)
			}
			if ok != (mode == "blip") {
				t.Fatalf("apply succeeded = %t:\n%s", ok, out)
			}
			got := c.cliInstance(clusterType + ".test")
			uid := c.holds(clusterType+".test", clusterAPIPath(name))
			if tainted := got.Status == "tainted"; tainted != (mode == "refused") {
				t.Fatalf("instance = %+v after %s", got, mode)
			}
			if mode == "refused" {
				if !strings.Contains(out, "fixture: no token") {
					t.Errorf("the error doesn't report the token refusal:\n%s", out)
				}
				if !strings.Contains(out, "terraform untaint '<address>'") {
					t.Errorf("the error doesn't say how to keep the cluster:\n%s", out)
				}
				c.must("untaint", clusterType+".test")
				c.must("apply", "-auto-approve")
			}
			after := c.cliInstance(clusterType + ".test")
			if after.Attributes.UID != uid || after.Attributes.State != "active" {
				t.Errorf("instance = %+v, want the active cluster %s", after, uid)
			}
			creates(1)
		})
	}
}

// shortTokens makes the platform's tokens last a second.
func shortTokens(resp *http.Response) error {
	if resp.StatusCode != http.StatusOK || !strings.HasSuffix(resp.Request.URL.Path, "/auth/token") {
		return nil
	}
	original := resp.Body
	defer original.Close()
	var token map[string]any
	if err := json.NewDecoder(original).Decode(&token); err != nil {
		return err
	}
	token["expires_in"] = 1
	return rewriteResponse(resp, resp.StatusCode, token)
}
