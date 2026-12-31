//go:build unix

package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestAccPipeline_RecoverAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "runner-loss")
	defer p.verifyBackend()
	p.plan("killed", 0)
	heldUID := p.applyKilled("killed", http.MethodPost, clusterCollection)
	uid := p.requireHeldCreate(heldUID)
	p.requireNoManagedState()
	p.reclaimBackendLock()

	hold := p.holdCreating()
	recovery := p.freshWorkingDirectory()
	start := p.recorder.mark()
	out, plan := recovery.plan("recover", 0)
	recovery.requireActions("recovery", plan, "create")
	mustSay(t, "recovery plan", out, "exists from an earlier apply", "This apply takes it over, because its create token matches. You don't need to do anything")
	hold.startApply()
	applied := recovery.apply("recover")
	hold.requireReleased(t)
	recovery.requireNoWrites(start, "the recovery's plan and apply")
	mustSay(t, "recovery apply", applied, "The cluster exists from an earlier apply", "This apply takes over", "because its create token matches")
	afterRecovery := p.recorder.mark()

	recovery.checkState(uid, "active")
	observed := recovery.observe()
	if observed.UID != uid {
		t.Fatalf("recovery changed the platform UID from %s to %s", uid, observed.UID)
	}
	if observed.State != "active" {
		t.Fatalf("the recovery recorded an active cluster, and the platform has %s %s", uid, observed.State)
	}
	if got := observed.Tags[createTokenKey]; got != p.token {
		t.Fatalf("recovered cluster token = %q, want the original create token", got)
	}
	recovery.requireSingleLiveCluster(uid)
	recovery.requireCreateResponses()
	recovery.adopt()
	recovery.destroy(uid)
	for _, row := range p.recorder.writesSince(afterRecovery) {
		if row.method == http.MethodPost && row.path == clusterCollection {
			t.Fatalf("Terraform sent a create after recovery had adopted the cluster: %+v", row)
		}
	}
}

// requireHeldCreate takes the cluster for this run's own only if a read by name
// shows the UID the held answer gave and the token the create sent. Another
// cluster can have taken the name since, and cleanup leaves that one alone.
func (p *pipelineRun) requireHeldCreate(uid string) string {
	p.t.Helper()
	if err := p.claimHeldCreate(uid); err != nil {
		p.t.Fatal(err)
	}
	return uid
}

func (p *pipelineRun) claimHeldCreate(uid string) error {
	p.t.Helper()
	if uid == "" {
		return errors.New("the held create response has no cluster UID")
	}
	p.cleanupOnlyUID = uid
	row := p.observe()
	if row.UID != uid {
		return fmt.Errorf("the cluster read returned UID %q, want held UID %q", row.UID, uid)
	}
	if row.Tags[createTokenKey] != p.token {
		return fmt.Errorf("cluster UID %q has a different create token", uid)
	}
	p.owned[uid] = true
	return nil
}

// freshWorkingDirectory starts the next pipeline run without carrying any CLI
// process, installed plugin, or local state directory over from the killed run.
// The remote backend, API recorder, configuration inputs, and ownership set are
// deliberately shared.
func (p *pipelineRun) freshWorkingDirectory() *pipelineRun {
	p.t.Helper()
	fresh := p.newDirectory()
	fresh.init()
	return fresh
}

func (p *pipelineRun) reclaimBackendLock() {
	p.t.Helper()
	path := "/" + p.name
	probeID := "recovery-probe-" + pipelineRandomHex(p.t, 8)
	probe := string(mustJSON(p.t, map[string]string{"ID": probeID}))
	status, holder := p.backend.requestPath(p.t, "LOCK", path, probe, p.backend.password)
	var lock struct {
		ID string `json:"ID"`
	}
	if status != http.StatusLocked || json.Unmarshal([]byte(holder), &lock) != nil || lock.ID == "" || lock.ID == probeID {
		p.t.Fatalf("dead runner LOCK probe = %d %s, want 423 with the holder's lock ID", status, holder)
	}
	status, _ = p.backend.requestPath(p.t, "UNLOCK", path, holder, p.backend.password)
	if status != http.StatusOK {
		p.t.Fatalf("UNLOCK with the dead runner's lock body answered %d, want 200", status)
	}
	p.t.Logf("dead runner LOCK probe returned 423 with ID %s, UNLOCK with the held body returned 200", lock.ID)
}

// applyKilled holds the accepted response until the runner process group is
// dead, so neither the CLI nor its provider can consume that response.
func (p *pipelineRun) applyKilled(label, method, path string) string {
	p.t.Helper()
	gate := p.recorder.holdAcceptedWrite(p.t, method, path)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer release()

	var providerPIDs []int
	killed := false
	out, err := p.runWithCoreFirstInterruption(p.signalAfterCoreFirst(gate.accepted, func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		var listErr error
		providerPIDs, listErr = pipelineProviderChildren(cmd.Process.Pid)
		if listErr != nil {
			p.t.Errorf("listing the runner's provider process: %v", listErr)
		} else if len(providerPIDs) != 1 {
			p.t.Errorf("provider processes before runner kill = %d, want one", len(providerPIDs))
		}
		killInterruptedReplacementCoreFirst(p.t, cmd, coreExited, nil)
		killed = true
	}), "apply", "-input=false", label+".tfplan", "-no-color")
	if !killed {
		p.t.Fatalf("the runner wasn't killed after an accepted %s %s response", method, path)
	}
	if err == nil {
		p.t.Fatal("the killed apply exited successfully")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		p.t.Fatalf("waiting for the killed apply: %v", err)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		p.t.Fatalf("killed apply status = %v, want SIGKILL", status)
	}
	requireProcessGone(p.t, cmdPID(exit), "runner")
	for _, pid := range providerPIDs {
		requireProcessGone(p.t, pid, "provider")
	}
	p.requireNoManualRecovery("killed apply", out)
	p.t.Logf("terraform apply %s killed with the accepted %s %s response held\n%s", label, method, path, out)
	return gate.uid
}

// cmdPID retains the process ID after Wait has released os.Process's handle.
func cmdPID(exit *exec.ExitError) int {
	return exit.Pid()
}

// signalAfterCoreFirst also ends an apply whose answer never comes, after
// createAnswerWait.
func (c *cliRun) signalAfterCoreFirst(accepted <-chan struct{}, signal func(*exec.Cmd, <-chan struct{})) func(*exec.Cmd, <-chan struct{}) {
	limit := createAnswerWait(c.t)
	return func(cmd *exec.Cmd, coreExited <-chan struct{}) {
		select {
		case <-accepted:
			c.t.Logf("apply event=gate.held time=%s pid=%d process_group=%d", interruptedReplacementLogTime(), cmd.Process.Pid, cmd.Process.Pid)
			signal(cmd, coreExited)
		case <-time.After(limit):
			c.t.Errorf("never reached the expected request or response in %s", limit)
			if err := killInterruptedReplacementProcessGroup(cmd.Process.Pid); err != nil {
				c.t.Error(err)
			}
		}
	}
}

func requireProcessGone(t *testing.T, pid int, role string) {
	t.Helper()
	if !testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, func(context.Context) bool {
		running, err := pipelineProcessRunning(pid)
		if err != nil {
			t.Errorf("checking the %s process %d: %v", role, pid, err)
			return true
		}
		return !running
	}) {
		t.Errorf("%s process %d is still running after the core-first kill", role, pid)
	}
}

func pipelineProcessRunning(pid int) (bool, error) {
	err := syscall.Kill(pid, 0)
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	if err != nil && !errors.Is(err, syscall.EPERM) {
		return false, err
	}
	// An orphaned provider can remain as a zombie until the init process reaps
	// it. It is already dead and cannot receive the held response.
	zombie, err := acceptanceProcessZombie(pid)
	return !zombie, err
}

func (p *pipelineRun) requireSingleLiveCluster(uid string) {
	p.t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), pipelineDeadline(p.t))
	defer cancel()
	// Read the cluster by name. A paginated list of the shared project can
	// skip this row when a parallel test deletes an earlier row between pages.
	row := p.read(ctx)
	var matches []string
	if pipelineLiveCluster(row) {
		matches = append(matches, row.UID)
	}
	if len(matches) != 1 || matches[0] != uid {
		p.t.Fatalf("live clusters with the original name have UIDs %v, want only %s", matches, uid)
	}
}

func pipelineLiveCluster(row *pipelineCluster) bool {
	return row != nil && row.State != "deleted"
}

func TestPipelineLiveClusterExcludesTombstone(t *testing.T) {
	t.Parallel()
	if pipelineLiveCluster(&pipelineCluster{UID: "fixture", State: "deleted"}) {
		t.Error("a deleted tombstone counted as a live cluster")
	}
	if !pipelineLiveCluster(&pipelineCluster{UID: "fixture", State: "active"}) {
		t.Error("an active cluster wasn't counted as live")
	}
}

func (p *pipelineRun) requireCreateResponses() {
	p.t.Helper()
	var statuses []int
	for _, row := range p.recorder.snapshot() {
		if row.method == http.MethodPost && row.path == clusterCollection {
			statuses = append(statuses, row.status)
		}
	}
	if len(statuses) != 1 {
		p.t.Fatalf("cluster create requests = %d, want 1", len(statuses))
	}
	if statuses[0] < 200 || statuses[0] >= 300 {
		p.t.Fatalf("first cluster create response = %d, want an accepted response", statuses[0])
	}
	p.t.Logf("cluster create response codes: %v", statuses)
}

// The platform can take longer than a minute to answer a create. The runner is
// killed once that answer comes, however late, up to a limit of its own.
func TestCreateAnswerWaitOutlastsASlowPlatform(t *testing.T) {
	if got := createAnswerWait(t); got != time.Minute {
		t.Errorf("on the fake, a create's answer has %s, want one minute", got)
	}
	t.Setenv(realConfirm, "fixture")
	runner := exec.Command("sleep", "60")
	runner.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := runner.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(runner.Process.Kill(), runner.Wait()); err != nil {
			t.Log(err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		accepted, killed := make(chan struct{}), false
		time.AfterFunc(10*time.Minute, func() { close(accepted) })
		wait := (&cliRun{t: t}).signalAfterCoreFirst(accepted, func(*exec.Cmd, <-chan struct{}) { killed = true })
		if wait(runner, nil); !killed {
			t.Error("the answer after ten minutes didn't end the runner")
		}
	})
	t.Setenv("ACC_REAL_PIPELINE_ANSWER_WAIT", "40m")
	if got := createAnswerWait(t); got != 40*time.Minute {
		t.Errorf("a create's answer has %s, want the 40 minutes that are set", got)
	}
}
