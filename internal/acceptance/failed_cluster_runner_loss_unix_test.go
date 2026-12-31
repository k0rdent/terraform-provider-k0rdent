//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

func TestAccFailedReplacement_RunnerLoss(t *testing.T) {
	fakeOnly(t, "it holds an accepted request to kill the runner at a known point")
	t.Parallel()
	for _, point := range []string{"delete-apply", "delete-destroy", "delete-adopt-destroy", "create-apply", "create-destroy"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, "failed-loss-"+point)
			defer p.verifyBackend()
			failed := p.failFirstApply(failedCreateMode{})
			p.planFailedReplacement("killed", failed)
			var replacement string
			if strings.HasPrefix(point, "delete") {
				p.applyKilled("killed", http.MethodDelete, p.path)
			} else {
				replacement = p.requireHeldCreate(p.applyKilled("killed", http.MethodPost, clusterCollection))
			}
			p.reclaimBackendLock()
			recovery := p.freshWorkingDirectory()
			if point == "delete-adopt-destroy" {
				recovery.addEnv("TF_VAR_adopt_only", "true")
				start := p.recorder.mark()
				out, code := recovery.runCode("apply", "-auto-approve")
				t.Logf("adopt-only recovery exited %d:\n%s", code, out)
				p.requireNoWrites(start, "adopt-only recovery after the delete")
				if code != 0 {
					t.FailNow()
				}
			}
			if strings.HasSuffix(point, "destroy") {
				checkFailedReplacementTeardown(t, recovery, replacement)
				return
			}
			before := p.recorder.mark()
			out, code := recovery.runCode("apply", "-auto-approve")
			t.Logf("ordinary recovery apply exited %d and sent %v:\n%s", code, p.recorder.writesSince(before), out)
			if code != 0 {
				t.FailNow()
			}
			observed := recovery.observe()
			if replacement == "" {
				p.requireWrites(before, "recovery after the delete", pipelineRequest{
					method: http.MethodPost, path: clusterCollection, status: http.StatusCreated,
				})
			} else {
				p.requireNoWrites(before, "recovery after the create")
				if observed.UID != replacement {
					t.Fatalf("recovery changed the replacement UID from %q to %q", replacement, observed.UID)
				}
			}
			if observed.UID == failed.UID {
				t.Fatal("recovery kept the failed UID")
			}
			recovery.ownCreated(observed.UID)
			recovery.checkState(observed.UID, "active")
			recovery.destroy(observed.UID)
			recovery.require404()
		})
	}
}

func checkFailedReplacementTeardown(t *testing.T, p *pipelineRun, replacement string) {
	t.Helper()
	start := p.recorder.mark()
	out, code := p.runCode("destroy", "-auto-approve")
	t.Logf("ordinary destroy exited %d and sent %v:\n%s", code, p.recorder.writesSince(start), out)
	if code != 0 {
		t.FailNow()
	}
	p.requireNoManagedState()
	if replacement != "" {
		p.requireNoWrites(start, "destroy without the replacement in state")
		if got := p.observe().UID; got != replacement {
			t.Fatalf("destroy changed the unbound replacement's UID from %q to %q", replacement, got)
		}
		p.addEnv("TF_VAR_adopt_only", "true")
		p.planAdoption("adopt", replacement)
		start = p.recorder.mark()
		p.apply("adopt")
		p.requireNoWrites(start, "adopt-only recovery")
		p.destroy(replacement)
	}
	p.require404()
}

// A replacement planned while the previous delete is pending has no
// permission to send another delete if the platform stops deleting.
func TestAccFailedReplacement_DoesNotRestartADelete(t *testing.T) {
	fakeOnly(t, "it changes the lifecycle state the plan sees")
	t.Parallel()
	p := newPipelineRun(t, "failed-loss-stale")
	defer p.verifyBackend()
	failed := p.failFirstApply(failedCreateMode{})
	p.editReads(func(body map[string]any) int {
		body["state"] = "deleting"
		return http.StatusOK
	})
	_, plan := p.plan("stale", 0)
	p.editReads(nil)
	p.requireActions("replacement while deleting", plan, "delete+create")
	start := p.recorder.mark()
	out := p.applyExpect("stale", 1)
	mustSay(t, "stale apply", out, "The cluster is no longer deleting", "the row stays in state", "terraform destroy")
	p.requireNoWrites(start, "stale apply")
	p.checkHeldUID(failed.UID)
	p.destroy(failed.UID)
}

func TestAccFailedReplacement_ExplicitDestroyOfDeletingRow(t *testing.T) {
	fakeOnly(t, "it changes the lifecycle state the plan sees")
	t.Parallel()
	for _, mode := range []string{"no-refresh", "saved", "another-uid"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := newPipelineRun(t, "failed-destroy-"+mode)
			defer p.verifyBackend()
			failed := p.failFirstApply(failedCreateMode{})
			p.editReads(func(body map[string]any) int {
				body["state"] = "deleting"
				return http.StatusOK
			})
			p.expect(0, "apply", "-refresh-only", "-auto-approve")
			p.checkState(failed.UID, "deleting")
			p.editReads(nil)
			if mode == "another-uid" {
				checkFailedDestroyAnotherUID(t, p)
				return
			}
			start := p.recorder.mark()
			if mode == "saved" {
				_, plan := p.plan("destroy-stale", 0, "-destroy", "-refresh=false")
				p.requireActions("saved destroy", plan, "delete")
				p.apply("destroy-stale")
			} else {
				p.expect(0, "destroy", "-refresh=false", "-auto-approve")
			}
			p.confirmDestroyed(failed.UID, start)
			p.requireNoManagedState()
		})
	}
}

func checkFailedDestroyAnotherUID(t *testing.T, p *pipelineRun) {
	t.Helper()
	_, plan := p.plan("destroy-foreign", 0, "-destroy", "-refresh=false")
	p.requireActions("saved destroy", plan, "delete")
	remadeOutside(t, clusterType, p.path, nil)
	other := fakeUID(t, p.path)
	start := p.recorder.mark()
	p.apply("destroy-foreign")
	p.requireNoWrites(start, "destroy over another UID")
	p.requireNoManagedState()
	if got := p.observe().UID; got != other {
		t.Fatalf("destroy left UID %q, want the other object %q", got, other)
	}
}
