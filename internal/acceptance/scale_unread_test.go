package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// The platform takes a scale, then refuses the reads after it for a while.
// State must hold the count that the platform has once the reads work again,
// so that a plan without a refresh doesn't hide a later edit.
func TestAccCluster_ScaleRecordsTheCountAfterRefusedReads(t *testing.T) {
	fakeOnly(t, "it refuses the fake's reads after a scale")
	t.Parallel()
	for _, tc := range []struct {
		name     string
		refusals int32
		ends     bool
		warns    string
		recorded bool
	}{
		{"the scale ends meanwhile", 4, true, "", true},
		{"the scale still runs", 4, false, "The scale is still running", false},
		{"the reads stay refused", 1 << 20, true, "The counts in state may be stale", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			name := "acc-unread-" + strings.ReplaceAll(strings.TrimPrefix(tc.name, "the "), " ", "-")
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var scales, refusals atomic.Int32
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == path+"/scale" {
					scales.Add(1)
					refusals.Store(tc.refusals)
				}
				return nil
			}, func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodGet || req.URL.Path != path || refusals.Add(-1) < 0 {
					return false
				}
				if tc.ends {
					// The fake moves an operation forward when it's read.
					if _, _, err := readFake(path); err != nil {
						t.Error(err)
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, err := w.Write([]byte(`{"error":{"code":403,"reason":"FORBIDDEN","message":"no access for now"}}`))
				return err == nil
			})
			write := func(count int) { c.write(markedClusterConfig(name, "scale-unread", count) + besideNetwork(name)) }
			write(2)
			c.must("apply", "-auto-approve")
			uid, beside := fakeUID(t, path), fakeUID(t, besideNetworkPath(name))

			write(3)
			out, ok := c.run("apply", "-auto-approve")
			refusals.Store(0)
			if ok || scales.Load() != 1 {
				t.Fatalf("the apply passed or sent %d scales, want an error after one:\n%s", scales.Load(), out)
			}
			mustSay(t, "the scale", out, "The cluster did not settle after scaling", tc.warns)
			if tc.warns == "" && (strings.Contains(out, "may be stale") || strings.Contains(out, "still running")) {
				t.Errorf("state has the final count, but the apply warns about it:\n%s", out)
			}
			if tc.recorded {
				mustSay(t, "the plan without a refresh", c.must("plan", "-refresh=false", "-detailed-exitcode"), "No changes")
				write(2)
				mustSay(t, "the plan back without a refresh", c.must("plan", "-refresh=false"), "node_count = 3 -> 2")
				write(3)
			}
			c.must("apply", "-auto-approve")
			c.must("plan", "-detailed-exitcode")
			if fakeUID(t, path) != uid || fakeUID(t, besideNetworkPath(name)) != beside || scales.Load() != 1 {
				t.Errorf("an object was replaced, or %d scales were sent", scales.Load())
			}
			mustSay(t, "the destroy", c.must("destroy", "-auto-approve"), "2 destroyed")
		})
	}
}
