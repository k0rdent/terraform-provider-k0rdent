package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccCluster_RejectedReadbackFollowUp(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "fixture supplies one contrary final response through a proxy")
	for _, tc := range []struct {
		name        string
		token, keep bool
		next        string
	}{
		{"durable-default", true, false, "same"},
		{"durable-keep", true, true, "same"},
		{"durable-token-missing", true, true, "no-token"},
		{"durable-foreign-token", true, true, "wrong-token"},
		{"durable-foreign-same-token", true, true, "same-token-new-uid"},
		{"durable-404-through-create", true, true, "404-through-create"},
		{"durable-unproven-404", true, true, "unproven-404"},
		{"durable-truly-gone", true, true, "gone"},
		{"no-token-default", false, false, "same"},
		{"no-token-keep", false, true, "same"},
		{"no-token-foreign", false, true, "foreign"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name := "acc-rejected-readback-" + tc.name
			path := clusterAPIPath(name)
			c := newCLIRun(t)
			t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
			var phase, active, post, deleteCount, patch atomic.Int32
			var fault atomic.Bool
			proxyClusterRequests(t, c, func(resp *http.Response) error {
				return editClusterRead(resp, path, func(row map[string]any) int {
					switch phase.Load() {
					case 0:
						if row["state"] == "active" && active.Add(1) == 2 {
							fault.Store(true)
							row["uid"] = pipelineForeignUID
						}
					case 1, 2:
						switch tc.next {
						case "no-token":
							delete(row, "tags")
						case "foreign":
							row["uid"] = pipelineForeignUID
						case "404-through-create", "unproven-404":
							if phase.Load() == 2 && post.Load() == 1 {
								clear(row)
								if tc.next == "404-through-create" {
									row["error"] = map[string]any{"code": 404, "message": "not found: cluster " + name, "requestId": "fixture"}
								} else {
									row["status"] = 404
								}
								return http.StatusNotFound
							}
						}
					}
					return http.StatusOK
				})
			}, func(_ http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.Method == http.MethodPost && req.URL.Path == clusterCollection:
					post.Add(1)
				case req.Method == http.MethodDelete && req.URL.Path == path:
					deleteCount.Add(1)
				case req.Method == http.MethodPatch && req.URL.Path == path:
					patch.Add(1)
				}
				return false
			})
			settings := ""
			if tc.keep {
				settings = keepCreate
			}
			config := importedFailed(name, name, settings)
			if tc.token {
				config = createOutcomeConfig(name, name, settings)
			}
			c.write(config)
			out, code := c.runCode("apply", "-auto-approve")
			if code != 1 || !fault.Load() || post.Load() != 1 || deleteCount.Load() != 0 {
				t.Fatalf("first apply exit=%d fault=%t POST=%d DELETE=%d\n%s", code, fault.Load(), post.Load(), deleteCount.Load(), out)
			}
			mustSay(t, "identity rejection", out, "Error: Could not confirm the cluster's identity", pipelineForeignUID)
			original := fakeUID(t, path)
			if tc.token {
				requireNoManagedState(t, c)
				mustSay(t, "cleared advice", out, "state records no cluster")
				if tc.next == "same" {
					c.must("destroy", "-auto-approve")
					if deleteCount.Load() != 0 || fakeUID(t, path) != original {
						t.Fatal("destroy without a state row removed the cluster")
					}
				}
			} else {
				assertTaintedClusterUID(t, c, path)
				mustSay(t, "taint advice", out, "terraform untaint")
			}
			switch tc.next {
			case "gone":
				deleteFakeFixture(t, path)
			case "wrong-token", "same-token-new-uid":
				deleteFakeFixture(t, path)
				token := outcomeToken
				if tc.next == "wrong-token" {
					token = "somebody-else-token"
				}
				seeded := seedCluster(t, clusterCollection, name, name, token, "active")
				t.Logf("out-of-band new cluster reused the ID: UID=%s original=%s same UID=%t", seeded, original, seeded == original)
			}
			phase.Store(1)
			out, planCode := c.runCode("plan", "-detailed-exitcode")
			t.Logf("next plan exit=%d: %s; POST=%d DELETE=%d", planCode, rejectedReadbackVerdictLines(out), post.Load(), deleteCount.Load())
			switch tc.next {
			case "no-token":
				// The name matches but the token is missing, so ownership is unverified. The
				// plan warns and apply refuses adoption.
				if planCode != 2 || !strings.Contains(out, "1 to add, 0 to change") {
					t.Fatalf("unexpected plan:\n%s", out)
				}
				mustSay(t, "the plan without a token", out, "has no create token", "the apply doesn't take it over")
			default:
				if planCode != 2 || !strings.Contains(out, "1 to add, 0 to change") {
					t.Fatalf("unexpected plan:\n%s", out)
				}
			}
			phase.Store(2)
			out, code = c.runCode("apply", "-auto-approve")
			phase.Store(3)
			after := fakeUID(t, path)
			t.Logf("next plain apply exit=%d: %s; delta POST=%d DELETE=%d PATCH=%d; original=%s after=%s same UID=%t",
				code, rejectedReadbackVerdictLines(out), post.Load()-1, deleteCount.Load(), patch.Load(), original, after, original == after)
			assertOutcome := func(wantCode, wantPost, wantDelete, wantPatch int32, same bool) {
				t.Helper()
				if int32(code) != wantCode || post.Load()-1 != wantPost || deleteCount.Load() != wantDelete ||
					patch.Load() != wantPatch || (original == after) != same {
					t.Fatalf("unexpected follow-up outcome:\n%s", out)
				}
			}
			switch {
			case tc.token && tc.next == "same":
				assertOutcome(0, 0, 0, 0, true)
				assertClusterInstance(t, c, original, "active", false)
				c.must("destroy", "-auto-approve")
				if deleteCount.Load() != 1 {
					t.Fatalf("destroy after claim sent %d DELETEs, want one", deleteCount.Load())
				}
				awaitFakeGone(t, path)
				requireNoManagedState(t, c)
			case tc.next == "no-token" || tc.next == "wrong-token":
				assertOutcome(1, 0, 0, 0, tc.next == "no-token")
				mustSay(t, "the refused apply", out, "already exists", "Nothing shows that this configuration created")
				requireNoManagedState(t, c)
			case tc.next == "same-token-new-uid":
				assertOutcome(0, 0, 0, 0, false)
				assertClusterInstance(t, c, after, "active", false)
			case tc.next == "404-through-create":
				assertOutcome(0, 1, 0, 0, true)
				assertClusterInstance(t, c, original, "active", false)
			case tc.next == "unproven-404":
				assertOutcome(1, 0, 0, 0, true)
			case tc.next == "gone":
				assertOutcome(0, 1, 0, 0, false)
			case !tc.token && tc.next == "same":
				// The create saw the cluster `active`, so it can be in use.
				assertOutcome(1, 0, 0, 0, true)
				mustSay(t, "the refused replacement", out, keepsDoubtful)
				assertClusterInstance(t, c, original, "active", true)
			case tc.next == "foreign":
				assertOutcome(1, 0, 0, 0, true)
				mustSay(t, "the refused apply", out, "is another cluster now", "already exists", "Nothing shows that this configuration created")
				requireNoManagedState(t, c)
			}
		})
	}
}

func rejectedReadbackVerdictLines(out string) string {
	var evidence []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Plan:") || strings.HasPrefix(line, "Error:") ||
			strings.Contains(line, "tainted, so must be replaced") ||
			strings.Contains(line, "exists from an earlier apply") ||
			strings.Contains(line, "has a different create token") ||
			strings.Contains(line, "sent no delete") ||
			strings.HasPrefix(line, "Apply complete!") {
			evidence = append(evidence, line)
		}
	}
	return strings.Join(evidence, " / ")
}
