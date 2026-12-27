//go:build unix

package acceptance

import (
	"cmp"
	"fmt"
	"strings"
	"testing"
)

// shrinkRun has a configuration with one worker, and another run that shares
// its create token.
type shrinkRun struct {
	*cliRun
	other *cliRun
	name  string
	path  string
}

func newShrinkRun(t *testing.T, name, extra string) shrinkRun {
	t.Helper()
	fakeOnly(t, "it needs a second run between a plan and its apply")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	r := shrinkRun{cliRun: newCLIRun(t), other: newCLIRun(t), name: name, path: clusterAPIPath(name)}
	for _, c := range []*cliRun{r.cliRun, r.other} {
		c.addEnv("TF_VAR_create_token", name)
	}
	r.write(r.config(1, extra))
	return r
}

func (r shrinkRun) config(workers int, extra string) string {
	return claimTokenVariable + claimClusterConfig("test", r.name, "acceptance", workers, claimTokenInput+extra)
}

func (r shrinkRun) otherRunWants(workers int) {
	r.t.Helper()
	r.other.write(r.config(workers, ""))
	r.other.must("apply", "-auto-approve")
}

func (r shrinkRun) requireWorkers(want float64) {
	r.t.Helper()
	pools, isList := decodeFakeRow(r.t, r.path)["nodePools"].([]any)
	if !isList {
		r.t.Fatal("the cluster has no node pools")
	}
	for _, entry := range pools {
		if pool, ok := entry.(map[string]any); ok && pool["id"] == accWorkerPool {
			if pool["nodeCount"] != want {
				r.t.Errorf("the platform has %v workers, want %v", pool["nodeCount"], want)
			}
			return
		}
	}
	r.t.Errorf("no worker pool in %v", pools)
}

// Another run makes the cluster, or scales it, after the plan. The saved plan
// didn't show those nodes, so its apply sends nothing. The next plan shows
// them, and its apply goes on.
func TestAccCreateToken_SavedPlanNeverRemovesNodesItDidNotShow(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"came", "grew"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			r := newShrinkRun(t, "acc-shrink-"+change, "")
			if change == "grew" {
				r.otherRunWants(3)
			}
			out := r.must("plan", "-out=saved.tfplan", "-no-color")
			if change == "grew" {
				mustSay(t, "the plan", out, accWorkerPool+" from 3 to 1", "takeover_shrink")
			}
			r.otherRunWants(4)
			uid := fakeUID(t, r.path)
			unchanged := clusterWrites(t, r.path)
			out, code := r.runCode("apply", "-no-color", "saved.tfplan")
			if code != 1 {
				t.Fatalf("the saved plan exited %d, want 1:\n%s", code, out)
			}
			mustSay(t, "the saved plan", out, "Provider produced inconsistent final plan", accWorkerPool+" from 4 to 1", "Plan again")
			unchanged("the saved plan")
			if rows := r.must("state", "list"); rows != "" {
				t.Errorf("the saved plan recorded %s", rows)
			}
			r.requireWorkers(4)

			mustSay(t, "the next plan", r.must("plan", "-out=again.tfplan", "-no-color"), accWorkerPool+" from 4 to 1", uid)
			r.must("apply", "again.tfplan")
			assertClusterInstance(t, r.cliRun, uid, "active", false)
			r.requireWorkers(1)
			r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
			r.must("destroy", "-auto-approve")
		})
	}
}

// Terraform hides the old row of a replacement from the plan of its create, so
// that plan shows a takeover with fewer nodes. Destroy-first deletes the
// cluster, and the create still goes through. Create-before-destroy really
// takes it over.
func TestAccCreateToken_ReplacementWithFewerNodes(t *testing.T) {
	t.Parallel()
	for order, extra := range map[string]string{
		"destroy-first": "", "create-first": "  lifecycle { create_before_destroy = true }\n",
	} {
		for _, mode := range []string{"saved", "direct"} {
			t.Run(order+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := newShrinkRun(t, "acc-shrink-"+order+"-"+mode, extra)
				r.write(r.config(4, extra))
				r.must("apply", "-auto-approve")
				uid := fakeUID(t, r.path)
				r.must("taint", clusterType+".test")
				r.write(r.config(1, extra))
				args := []string{"apply", "-auto-approve"}
				if mode == "saved" {
					r.must("plan", "-out=replace.tfplan")
					args = []string{"apply", "replace.tfplan"}
				}
				r.must(args...)
				now := fakeUID(t, r.path)
				if (now == uid) != (order == "create-first") {
					t.Errorf("the replacement went from UID %s to %s", uid, now)
				}
				assertClusterInstance(t, r.cliRun, now, "active", false)
				r.requireWorkers(1)
				r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
				r.must("destroy", "-auto-approve")
			})
		}
	}
}

// uidShrinkRun lost its state, and names a larger cluster by its UID.
type uidShrinkRun struct {
	shrinkRun
	uid string
}

// newUIDShrinkRun makes the cluster with the token held, or with none if it's "".
func newUIDShrinkRun(t *testing.T, name, held string) uidShrinkRun {
	t.Helper()
	r := newShrinkRun(t, name, "")
	extra := ""
	if held != "" {
		extra = fmt.Sprintf("  create_token = %q\n", held)
	}
	r.other.write(claimClusterConfig("test", name, "acceptance", 4, extra))
	r.other.must("apply", "-auto-approve")
	return uidShrinkRun{shrinkRun: r, uid: fakeUID(t, r.path)}
}

func (r uidShrinkRun) names(uid, extra string) {
	r.t.Helper()
	r.write(claimTokenVariable + claimClusterConfig("test", r.name, "acceptance", 1, fmt.Sprintf("  adopt_uid = %q\n", uid)+extra))
}

// `adopt_uid` alone takes over a cluster with more nodes. The plan shows them,
// so the first apply ends the takeover, saved or not.
func TestAccAdoptUID_TakesOverAClusterWithMoreNodes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"saved", "direct"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			r := newUIDShrinkRun(t, "acc-uid-shrink-"+mode, "")
			r.names(r.uid, "")
			args := []string{"apply", "-auto-approve"}
			if mode == "saved" {
				out := r.must("plan", "-out=saved.tfplan")
				mustSay(t, "the plan", out, accWorkerPool+" from 4 to 1", r.uid, "takeover_shrink")
				args = []string{"apply", "saved.tfplan"}
			}
			r.must(args...)
			assertClusterInstance(t, r.cliRun, r.uid, "active", false)
			r.requireWorkers(1)
			r.step("one more plan", 0, "No changes", "plan", "-detailed-exitcode")
			r.must("destroy", "-auto-approve")
		})
	}
}

// Without a valid proof the plan promises nothing, and the apply says why
// instead of asking for one more plan.
func TestAccAdoptUID_ShowsNoLostNodesWithoutAProof(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, held, named, extra string }{
		{name: "wrong-uid", named: "2b7e1c52-6a0f-4d0b-9f3e-5c1d2a7b8e90"},
		{name: "other-token", held: "the-token-of-somebody-else", extra: claimTokenInput},
	} {
		for _, mode := range []string{"saved", "direct"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				r := newUIDShrinkRun(t, "acc-uid-"+tc.name+"-"+mode, tc.held)
				r.names(cmp.Or(tc.named, r.uid), tc.extra)
				unchanged := clusterWrites(t, r.path)
				args := []string{"apply", "-auto-approve"}
				if mode == "saved" {
					if out := r.must("plan", "-out=saved.tfplan"); strings.Contains(out, "lose nodes") {
						t.Errorf("the plan promises a takeover:\n%s", out)
					}
					args = []string{"apply", "saved.tfplan"}
				}
				out, code := r.runCode(args...)
				if code != 1 {
					t.Fatalf("the apply exited %d, want 1:\n%s", code, out)
				}
				mustSay(t, "the apply", out, "already exists", "not taken over")
				unchanged("the apply")
				requireNoManagedState(t, r.cliRun)
				if uid := fakeUID(t, r.path); uid != r.uid {
					t.Errorf("the cluster went from UID %s to %s", r.uid, uid)
				}
				r.requireWorkers(4)
			})
		}
	}
}
