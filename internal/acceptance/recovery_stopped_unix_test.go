//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// TestAccCreateToken_RecoveryStoppedAroundItsWrite interrupts recovery after
// the platform accepts a create and the first runner stops. The next run finds
// the cluster by token and renames it. A signal during the rename leaves no
// row. If only the response is lost, the run records the cluster. A subsequent
// apply or teardown can use the same cluster.
func TestAccCreateToken_RecoveryStoppedAroundItsWrite(t *testing.T) {
	fakeOnly(t, "it loses the answer to a write the fake accepted")
	t.Parallel()
	for _, stop := range []struct {
		name string
		sig  syscall.Signal
	}{{"lost", 0}, {"sigint", syscall.SIGINT}, {"sigterm", syscall.SIGTERM}} {
		for next, finish := range map[string]func(*pipelineRun, string){
			"retry": (*pipelineRun).requireRetryKeeps, "teardown": (*pipelineRun).requireTeardownDeletes,
		} {
			t.Run(stop.name+"/"+next, func(t *testing.T) {
				t.Parallel()
				p := newPipelineRun(t, "rec-"+stop.name+"-"+next)
				defer p.verifyBackend()
				p.plan("killed", 0)
				p.applyKilled("killed", http.MethodPost, clusterCollection)
				p.requireNoManagedState()
				p.reclaimBackendLock()
				p.wait("active")
				uid := p.observe().UID
				p.owned[uid] = true

				recovery := p.freshWorkingDirectory()
				recovery.addEnv("TF_VAR_display_name", p.name+"-renamed")
				recovery.plan("recover", 0)
				recovery.stopAtRename("recover", stop.sig)
				if got := recovery.observe(); got.UID != uid || got.State != "active" {
					t.Fatalf("the stopped recovery left UID %s in state %s, want %s active", got.UID, got.State, uid)
				}
				if stop.sig == 0 {
					recovery.checkState(uid, "active")
				} else {
					recovery.requireNoManagedState()
				}
				finish(recovery.freshWorkingDirectory(), uid)
			})
		}
	}
}

// stopAtRename applies a saved plan until the platform accepted the new name.
// Then it signals the run while the answer is on its way, or without a signal
// it answers 503 instead.
func (p *pipelineRun) stopAtRename(label string, sig syscall.Signal) {
	p.t.Helper()
	run := interruptedPost{c: p.cliRun, recorder: p.recorder}
	if sig == 0 {
		var lost atomic.Bool
		p.recorder.setResponseEdit(func(resp *http.Response) error {
			if !pipelineResponseIs(resp, http.MethodPatch, p.path, http.StatusOK) || !lost.CompareAndSwap(false, true) {
				return nil
			}
			return pipelineFixtureError(resp, http.StatusServiceUnavailable, "UNAVAILABLE", "fixture: the answer was lost")
		})
		defer p.recorder.setResponseEdit(nil)
		run.start(p.t, label+".tfplan")
		out := <-run.done
		if !lost.Load() || !strings.Contains(out, "Apply complete!") {
			p.t.Fatalf("the recovery didn't finish after its write of the new name was answered with 503:\n%s", out)
		}
		p.t.Logf("recovery whose answer was lost:\n%s", out)
		return
	}
	gate := p.recorder.holdAcceptedWrite(p.t, http.MethodPatch, p.path)
	run.start(p.t, label+".tfplan")
	select {
	case <-gate.accepted:
	case out := <-run.done:
		p.t.Fatalf("the recovery ended before it sent the new name:\n%s", out)
	case <-time.After(2 * time.Minute):
		p.t.Fatal("the recovery never sent the new name")
	}
	run.signal(sig)
	run.stopsWithin(time.Second)
	close(gate.release)
	p.t.Logf("recovery stopped with %s:\n%s", sig, <-run.done)
}

func (p *pipelineRun) requireRetryKeeps(uid string) {
	p.t.Helper()
	p.plan("retry", 0)
	p.apply("retry")
	if got := p.observe().UID; got != uid {
		p.t.Fatalf("the next plain apply deleted the healthy cluster %s and made %s", uid, got)
	}
	p.checkDisplay(uid, p.name+"-renamed")
	p.expect(0, "plan", "-input=false", "-detailed-exitcode")
	p.requireCreates(1)
	p.adopt()
	p.destroy(uid)
}

func (p *pipelineRun) requireTeardownDeletes(uid string) {
	p.t.Helper()
	start := p.recorder.mark()
	p.planAdoption("adopt", uid)
	p.apply("adopt")
	p.requireNoWrites(start, "adoption")
	p.checkState(uid, "active")
	p.destroy(uid)
	p.requireCreates(1)
}
