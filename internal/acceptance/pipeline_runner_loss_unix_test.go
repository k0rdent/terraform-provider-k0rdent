//go:build unix

package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestAccPipeline_RecoverAfterRunnerLoss(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "runner-loss", false)
	defer p.verifyBackend()
	p.plan("killed", 0)
	p.applyKilled("killed", http.MethodPost, clusterCollection)

	uid := p.observe().UID
	p.owned[uid] = true
	p.requireNoManagedState()
	p.reclaimBackendLock()

	recovery := p.freshWorkingDirectory()
	out, plan := recovery.plan("recover", 0)
	recovery.requireActions("recovery", plan, "create")
	mustSay(t, "recovery plan", out, "applying sends a create request", "answers 409", "adopts the cluster")
	applied := recovery.apply("recover")
	mustSay(t, "recovery apply", applied, "answered 409", "its create token matches")
	afterRecovery := p.recorder.mark()

	recovery.checkState(uid, "active", true)
	observed := recovery.observe()
	if observed.UID != uid {
		t.Fatalf("recovery changed the platform UID from %s to %s", uid, observed.UID)
	}
	if got := observed.Tags[createTokenKey]; got != p.token {
		t.Fatalf("recovered cluster token = %q, want the original create token", got)
	}
	recovery.requireSingleLiveCluster(uid)
	recovery.requireCreateResponses()
	recovery.adopt()
	recovery.destroy(1, uid)
	for _, row := range p.recorder.writesSince(afterRecovery) {
		if row.method == http.MethodPost && row.path == clusterCollection {
			t.Fatalf("Terraform sent a create after recovery had adopted the cluster: %+v", row)
		}
	}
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
func (p *pipelineRun) applyKilled(label, method, path string) {
	p.t.Helper()
	gate := p.recorder.holdAcceptedWrite(p.t, method, path)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(gate.release) }) }
	defer release()

	var providerPIDs []int
	killed := false
	out, err := p.runWith(p.signalAfter(gate.accepted, func(cmd *exec.Cmd) {
		var listErr error
		providerPIDs, listErr = pipelineProviderChildren(cmd.Process.Pid)
		if listErr != nil {
			p.t.Errorf("listing the runner's provider process: %v", listErr)
		} else if len(providerPIDs) != 1 {
			p.t.Errorf("provider processes before runner kill = %d, want one", len(providerPIDs))
		}
		if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil {
			p.t.Errorf("killing the runner process group: %v", killErr)
			release()
		} else {
			killed = true
		}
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
}

// cmdPID retains the process ID after Wait has released os.Process's handle.
func cmdPID(exit *exec.ExitError) int {
	return exit.Pid()
}

func (p *pipelineRun) runWith(started func(*exec.Cmd), args ...string) (string, error) {
	p.t.Helper()
	cmd := p.command(args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stdout
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	if started != nil {
		started(cmd)
	}
	err := cmd.Wait()
	return stdout.String(), err
}

func (p *pipelineRun) signalAfter(accepted <-chan struct{}, signal func(*exec.Cmd)) func(*exec.Cmd) {
	return func(cmd *exec.Cmd) {
		select {
		case <-accepted:
			signal(cmd)
		case <-time.After(time.Minute):
			p.t.Error("never saw the accepted write response")
			if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
				p.t.Error(err)
			}
		}
	}
}

// pipelineProviderChildren identifies the provider Terraform launched as its
// direct child. Capturing its PID before killing the group lets the test prove
// that killing the runner took the installed provider down too.
func pipelineProviderChildren(runnerPID int) ([]int, error) {
	out, err := exec.Command("ps", "-eo", "pid=,ppid=,args=").Output()
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		pid, pidErr := strconv.Atoi(fields[0])
		ppid, ppidErr := strconv.Atoi(fields[1])
		command := strings.Join(fields[2:], " ")
		if pidErr == nil && ppidErr == nil && ppid == runnerPID &&
			strings.Contains(command, "terraform-provider-"+provider.ProviderTypeName+"_") {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func requireProcessGone(t *testing.T, pid int, role string) {
	t.Helper()
	if !testwait.Within(t.Context(), 5*time.Second, 10*time.Millisecond, func() bool {
		running, err := pipelineProcessRunning(pid)
		if err != nil {
			t.Errorf("checking the %s process %d: %v", role, pid, err)
			return true
		}
		return !running
	}) {
		t.Errorf("%s process %d is still running after the process-group kill", role, pid)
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
	stat, psErr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	if psErr == nil && strings.HasPrefix(strings.TrimSpace(string(stat)), "Z") {
		return false, nil
	}
	return true, nil
}

func (p *pipelineRun) requireSingleLiveCluster(uid string) {
	p.t.Helper()
	ctx, cancel := context.WithDeadline(context.Background(), pipelineDeadline(p.t))
	defer cancel()
	// Read the cluster by name. A paginated list of the shared project can
	// skip this row when a parallel test deletes an earlier row between pages.
	row := p.read(ctx)
	var matches []string
	if row != nil {
		matches = append(matches, row.UID)
	}
	if len(matches) != 1 || matches[0] != uid {
		p.t.Fatalf("live clusters with the original name have UIDs %v, want only %s", matches, uid)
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
	if len(statuses) != 2 {
		p.t.Fatalf("cluster create requests = %d, want 2", len(statuses))
	}
	if statuses[0] < 200 || statuses[0] >= 300 {
		p.t.Fatalf("first cluster create response = %d, want an accepted response", statuses[0])
	}
	for _, status := range statuses[1:] {
		if status != http.StatusConflict {
			p.t.Fatalf("cluster create response codes = %v, want one accepted response followed only by 409", statuses)
		}
	}
	p.t.Logf("cluster create response codes: %v", statuses)
}
