package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccBusyClusterDestroyAdvice(t *testing.T) {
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
				if out, ok := c.run("apply", "-auto-approve"); !ok {
					t.Fatalf("fixture apply failed:\n%s", out)
				}
				building.Store(true)
				out, code := c.runCode("plan", "-destroy", "-out=destroy.tfplan")
				if code != 0 {
					t.Fatalf("busy destroy plan exited %d:\n%s", code, out)
				}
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
				out, code = c.runCode("apply", "destroy.tfplan")
				if code != 1 {
					t.Fatalf("busy destroy apply exited %d:\n%s", code, out)
				}
				mustSay(t, "busy destroy apply", out, "operation did not finish before the destroy timed out")
				assertManualAdvice(t, out, untaint)
			})
		}
	}
}

func assertManualAdvice(t *testing.T, out string, untaint bool) {
	t.Helper()
	flat := strings.Join(strings.Fields(strings.ReplaceAll(out, "│", " ")), " ")
	if strings.Contains(flat, "terraform untaint") != untaint || strings.Contains(flat, "terraform import") ||
		strings.Contains(flat, "terraform state ") {
		t.Errorf("manual recovery advice (want untaint = %t):\n%s", untaint, out)
	}
}

func TestAccCreateTokenWarningExplainsConflictAndAdopts(t *testing.T) { //nolint:paralleltest // Counts every cluster create the fake serves.
	const name = "acc-token-adoption-warning"
	c := newCLIRun(t)
	uid := seedAdoptCandidate(t, name, outcomeToken)
	c.write(createOutcomeConfig(name, "acceptance", keepCreate))
	out, code := c.runCode("plan", "-out=normal.tfplan")
	if code != 0 {
		t.Fatalf("normal plan exited %d:\n%s", code, out)
	}
	mustSay(t, "normal plan", out, "1 to add, 0 to change, 0 to destroy",
		"If this plan lists a create for it, applying sends a create request. If the platform answers 409 and the token still matches, the provider adopts the cluster, records its UID and waits for it.")
	assertManualAdvice(t, out, false)
	creates := &requestCounter{method: http.MethodPost, path: clusterCollection}
	creates.start(t)()
	if out, ok := c.run("apply", "normal.tfplan"); !ok {
		t.Fatalf("saved token adoption failed:\n%s", out)
	}
	requireCreateCount(t, creates, 1)
	if got := c.cliInstance(clusterType + ".test"); got.Attributes.UID != uid {
		t.Fatalf("adopted UID %s, want %s", got.Attributes.UID, uid)
	}
}
