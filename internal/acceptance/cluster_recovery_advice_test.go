package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccCluster_BusyClusterDestroyAdvice(t *testing.T) {
	t.Parallel()
	// The default, neither `keep` nor a create token, still advises untaint.
	for _, mode := range []string{"keep", "token", "default"} {
		for _, busy := range []string{"cancel", "wait"} {
			name := fmt.Sprintf("acc-busy-advice-%s-%s", busy, mode)
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				c := newCLIRun(t)
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				var building atomic.Bool
				proxyClusterRequests(t, c, func(resp *http.Response) error {
					return editClusterRead(resp, clusterAPIPath(name), func(row map[string]any) int {
						if building.Load() && row["state"] == "active" {
							row["state"] = "creating"
						}
						return http.StatusOK
					})
				}, func(w http.ResponseWriter, req *http.Request) bool {
					if !building.Load() || req.Method != http.MethodDelete || req.URL.Path != clusterAPIPath(name) {
						return false
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					_, _ = fmt.Fprint(w, `{"code":"CONFLICT","message":"the cluster is creating"}`)
					return true
				})
				settings := fmt.Sprintf("  on_destroy_busy = %q\n  timeouts {\n    delete = \"1s\"\n  }\n", busy)
				if mode == "keep" {
					settings += keepCreate
				}
				config := createOutcomeConfig(name, name, settings)
				if mode == "default" {
					config = importedFailed(name, name, settings)
				}
				c.write(config)
				c.must("apply", "-auto-approve")
				building.Store(true)
				out := c.must("plan", "-destroy", "-out=destroy.tfplan")
				// Under keep or a create token the adopt-then-destroy flow recovers,
				// so only the default is told to untaint.
				untaint := mode == "default"
				if busy == "cancel" {
					mustSay(t, "busy destroy plan", out, "will cancel the operation it is running")
					assertManualAdvice(t, out, untaint)
					return
				}
				mustSay(t, "busy destroy plan", out, "will wait for the operation it is running")
				assertManualAdvice(t, out, false)
				out, code := c.runUnthrottled(func() { c.must("plan", "-destroy", "-out=destroy.tfplan") }, "apply", "destroy.tfplan")
				if code != 1 {
					t.Fatalf("busy destroy apply exited %d:\n%s", code, out)
				}
				mustSay(t, "busy destroy apply", out, "operation did not finish before the destroy timed out")
				assertManualAdvice(t, out, untaint)
			})
		}
	}
}

func TestAccCluster_DestroyOfGoneClusterSucceeds(t *testing.T) {
	fakeOnly(t, "it edits the fake's cancel response and counts its requests")
	t.Parallel()
	for _, mode := range []string{"gone-before-delete", "cancel-404"} {
		t.Run(mode, func(t *testing.T) {
			name := "acc-destroy-" + mode
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			var cancels atomic.Int32
			if mode == "cancel-404" {
				seedCluster(t, clusterCollection, name, neverSettles, outcomeToken, "creating")
				proxyClusterRequests(t, c, nil, func(w http.ResponseWriter, req *http.Request) bool {
					if req.Method != http.MethodPost || req.URL.Path != path+"/cancel" {
						return false
					}
					cancels.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusNotFound)
					_, _ = fmt.Fprint(w, `{"error":{"code":404,"reason":"NOT_FOUND","message":"cluster not found"}}`)
					return true
				})
				c.write(createOutcomeConfig(name, neverSettles, keepCreate+"  adopt_only = true\n"))
			} else {
				t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
				c.write(createOutcomeConfig(name, "acceptance", keepCreate))
			}
			if mode == "cancel-404" {
				c.must("import", clusterType+".test", accRegion+"/"+accProject+"/"+name)
			} else {
				c.must("apply", "-auto-approve")
			}
			c.must("plan", "-destroy", "-out=gone.tfplan")
			if mode == "gone-before-delete" {
				cancelAndRemoveFromFake(t, name)
				awaitFakeGone(t, path)
				unchanged := clusterWrites(t, path)
				c.must("apply", "gone.tfplan")
				unchanged("destroy after the cluster disappeared")
			} else {
				deletes := countRequests(t, http.MethodDelete, path)
				c.must("apply", "gone.tfplan")
				deletes(1)
				if got := cancels.Load(); got != 1 {
					t.Fatalf("got %d cancel attempts, want one 404", got)
				}
			}
			requireNoManagedState(t, c)
		})
	}
}

func assertManualAdvice(t *testing.T, out string, untaint bool) {
	t.Helper()
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	mustNotSay(t, "busy destroy", out, "terraform import", "terraform state ", "-replace")
	if strings.Contains(flat, "terraform untaint") != untaint {
		t.Errorf("manual recovery advice (want untaint = %t):\n%s", untaint, out)
	}
}
