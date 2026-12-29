package acceptance

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// A cluster create renews its token while it waits. One failed renewal leaves
// the create running. When no token can be had, following the error's advice
// keeps the same cluster.
func TestAccCluster_CreateRenewsItsToken(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	for _, mode := range []string{"blip", "refused"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-token-renewal-" + mode
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			creates := countRequests(t, http.MethodPost, clusterCollection)
			var created, failed atomic.Int32
			proxyClusterRequests(t, c, shortTokens, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost && r.URL.Path == clusterCollection {
					created.Add(1)
				}
				if !strings.HasSuffix(r.URL.Path, "/auth/token") || created.Load() == 0 || !failed.CompareAndSwap(0, 1) {
					return false
				}
				status := http.StatusServiceUnavailable
				if mode == "refused" {
					status = http.StatusUnauthorized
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
			if n := failed.Load(); n != 1 {
				t.Fatalf("%d token renewals failed, want 1:\n%s", n, out)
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
				if !strings.Contains(out, "terraform untaint <address>") {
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
