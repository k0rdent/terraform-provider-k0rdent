//go:build unix

package acceptance

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccCluster_TakesOverAnUndatedFailureWithAShortTimeout takes over a failed
// create whose failure time can't be told, with less time than the recovery
// window. Each apply starts counting again, so an apply that stops at
// `timeouts.create` never gets to the end of the window.
func TestAccCluster_TakesOverAnUndatedFailureWithAShortTimeout(t *testing.T) {
	fakeOnly(t, "it drops the failure's times from the platform's answers")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	t.Parallel()
	for name, undated := range map[string]struct {
		date, completed bool
		poll            string
		slow            time.Duration
		limit           string
	}{
		"dated":          {},
		"no-date":        {date: true},
		"no-completed":   {completed: true},
		"neither-is-set": {date: true, completed: true},
		// The next poll after the first comes later than the window and its reads.
		"long-poll": {completed: true, poll: "45s"},
		// The reads before the wait use up most of the timeout.
		"slow-reads": {completed: true, slow: 2 * time.Second, limit: "5s"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			id := "acc-undated-" + name
			path := clusterAPIPath(id)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
			other := "acc-undated-other-" + name
			otherUID := seedCluster(t, clusterCollection, other, "acceptance", other+"-token", "active")
			otherWrites := clusterWrites(t, clusterAPIPath(other))

			c := newCLIRun(t)
			var slow atomic.Bool
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				if undated.date {
					resp.Header.Del("Date")
				}
				return editClusterRead(resp, path, func(row map[string]any) int {
					if op, ok := row["operation"].(map[string]any); ok && undated.completed {
						delete(op, "completedAt")
					}
					return http.StatusOK
				})
			}, func(w http.ResponseWriter, req *http.Request) bool {
				if slow.Load() && req.Method == http.MethodGet && req.URL.Path == path {
					select {
					case <-time.After(undated.slow):
					case <-req.Context().Done():
					}
				}
				if undated.date {
					w.Header()["Date"] = nil // Go's server adds a Date unless the key is present.
				}
				return false
			})
			config := func(limit string) string {
				return importedFailed(id, createFails, fmt.Sprintf("  create_token = %q\n  timeouts { create = %q }\n", id+"-token", limit))
			}
			c.write(config("30s"))
			if out, code := c.runCode("apply", "-auto-approve"); code != 1 {
				t.Fatalf("the failing create exited %d, want 1:\n%s", code, out)
			}
			uid, tags := fakeUID(t, path), fakeTags(t, path)
			c.must("state", "rm", clusterType+".test")

			if undated.poll != "" {
				c.addEnv(provider.EnvVar("POLL_INTERVAL"), undated.poll)
			}
			slow.Store(undated.slow > 0)
			c.write(config(cmp.Or(undated.limit, "1s")))
			out, code := c.runCode("apply", "-auto-approve", "-no-color")
			if code != 1 {
				t.Fatalf("taking over the failed cluster exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "takeover", out, "The cluster's create failed", "the next plan replaces it")
			const longer = "The apply waited longer than `timeouts.create`"
			if undated.date || undated.completed {
				mustSay(t, "undated takeover", out, longer, "within 2s, so this apply waited up to 32s more")
			} else {
				mustNotSay(t, "dated takeover", out, longer)
			}
			slow.Store(false)
			c.addEnv(provider.EnvVar("POLL_INTERVAL"), "50ms")
			assertCreateOutcome(t, c, id, "failed", true)
			if got := fakeUID(t, path); got != uid {
				t.Fatalf("the takeover changed the cluster UID from %q to %q", uid, got)
			}
			if got := fakeTags(t, path); !maps.Equal(got, tags) {
				t.Fatalf("the takeover changed the tags from %v to %v", tags, got)
			}

			mustSay(t, "next plan", c.must("plan", "-no-color"), "1 to add, 0 to change, 1 to destroy")

			c.must("destroy", "-auto-approve", "-refresh=false")
			if status, _, err := readFake(path); status != http.StatusNotFound || err != nil {
				t.Fatalf("destroy left the cluster reading HTTP %d, %v", status, err)
			}
			otherWrites("the takeover and destroy")
			if got := fakeUID(t, clusterAPIPath(other)); got != otherUID {
				t.Fatalf("the other cluster's UID changed from %q to %q", otherUID, got)
			}
		})
	}
}

// TestAccCluster_AKeptUndatedFailureNamesWhatEndsIt follows the error for a
// failed create that state kept after a timeout, when the answers have no
// `Date` header and `timeouts.create` is shorter than the recovery window.
func TestAccCluster_AKeptUndatedFailureNamesWhatEndsIt(t *testing.T) {
	fakeOnly(t, "it drops the Date header from the platform's answers")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "TF_ACC is not set, so there is no fake to run against")
	}
	t.Parallel()
	for _, way := range []string{"longer-timeout", "destroy"} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			id := "acc-undated-kept-" + way
			path := clusterAPIPath(id)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, id) })
			other := "acc-undated-kept-other-" + way
			otherUID := seedCluster(t, clusterCollection, other, "acceptance", other+"-token", "active")
			otherWrites := clusterWrites(t, clusterAPIPath(other))

			c := newCLIRun(t)
			var creating atomic.Bool
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				resp.Header.Del("Date")
				return editClusterRead(resp, path, func(row map[string]any) int {
					if op, ok := row["operation"].(map[string]any); ok && creating.Load() {
						row["state"], op["status"] = "creating", "Running"
						delete(op, "completedAt")
					}
					return http.StatusOK
				})
			}, func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header()["Date"] = nil
				return false
			})
			config := func(limit string) string {
				return importedFailed(id, createFails, fmt.Sprintf("  create_token = %q\n  timeouts { create = %q }\n", id+"-token", limit)+keepCreate)
			}
			creating.Store(true)
			c.write(config("2s"))
			c.must("apply", "-auto-approve")
			creating.Store(false)
			uid := fakeUID(t, path)

			c.write(config("1s"))
			var said string
			for range 2 {
				out, code := c.runCode("apply", "-auto-approve", "-no-color")
				if code != 1 {
					t.Fatalf("the apply inside the window exited %d, want 1:\n%s", code, out)
				}
				said = strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
				mustSay(t, "short apply", said, "Another apply with the same `timeouts.create` ends the same way.", "run `terraform destroy`")
				mustNotSay(t, "short apply", said, "Plan again with the same configuration")
			}

			if way == "longer-timeout" {
				_, rest, _ := strings.Cut(said, "set `timeouts.create` to `")
				limit, _, found := strings.Cut(rest, "` or more and apply")
				if !found {
					t.Fatalf("the error names no timeout:\n%s", said)
				}
				c.write(config(limit))
				out, code := c.runCode("apply", "-auto-approve", "-no-color")
				if code != 1 {
					t.Fatalf("the longer apply exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "longer apply", out, "State records the failure")
				if got := fakeUID(t, path); got != uid {
					t.Fatalf("the longer apply changed the cluster UID from %q to %q", uid, got)
				}
				mustSay(t, "next plan", c.must("plan", "-no-color"), "1 to add, 0 to change, 1 to destroy")
			}
			c.must("destroy", "-auto-approve")
			if status, _, err := readFake(path); status != http.StatusNotFound || err != nil {
				t.Fatalf("destroy left the cluster reading HTTP %d, %v", status, err)
			}
			otherWrites("the applies and destroy")
			if got := fakeUID(t, clusterAPIPath(other)); got != otherUID {
				t.Fatalf("the other cluster's UID changed from %q to %q", otherUID, got)
			}
		})
	}
}
