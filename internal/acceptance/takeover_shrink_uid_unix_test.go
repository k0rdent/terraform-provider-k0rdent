//go:build unix

package acceptance

import (
	"cmp"
	"fmt"
	"strings"
	"testing"
)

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

// TestAccAdoptUID_TakesOverAClusterWithMoreNodes checks that `adopt_uid` alone
// permits takeover of a larger cluster. The plan shows the node reduction, so
// the first apply can complete the takeover with or without a saved plan.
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

// TestAccAdoptUID_ShowsNoLostNodesWithoutAProof checks that a plan without
// valid ownership evidence doesn't predict node removal. Apply must explain the
// refusal without requesting another plan.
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
				mustSay(t, "the apply", out, "already exists", "Nothing shows that this configuration created")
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
