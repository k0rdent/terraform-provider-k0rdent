//go:build unix

package acceptance

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

func TestAccNewCluster_EmptyDestroyRejectsAWriteOnTheWire(t *testing.T) {
	fakeOnly(t, "plants an unexpected DELETE against the fake")
	t.Parallel()
	p := newPipelineRun(t, "empty-destroy")
	defer p.verifyBackend()
	uid := p.create()
	stale := p.withCopiedState()
	defer stale.verifyBackend()
	p.destroy(uid)

	start := stale.recorder.mark()
	plan := stale.saveDestroyPlan("gone")
	if rows := pipelineManagedChanges(plan); len(rows) != 0 {
		t.Fatalf("the stale state planned %d managed changes after the cluster disappeared", len(rows))
	}
	applied := stale.recorder.mark()
	applyEmptyDestroyWithPlantedWrite(t, stale)
	stale.requireNoManagedState()

	trace := stale.recorder.traceSince(stale.path, start)
	if err := checkDestroyRetry(plan, stale.address(), uid, stale.path, trace, applied-start); err == nil ||
		!strings.Contains(err.Error(), "the empty destroy plan sent") {
		t.Fatalf("an unexpected DELETE in the empty apply passed its request check: %v, requests %v", err, trace.rows)
	}
}

func applyEmptyDestroyWithPlantedWrite(t *testing.T, p *pipelineRun) {
	t.Helper()
	backendPath := "/" + p.name
	const lock = `{"ID":"empty-destroy-wire-fixture"}`
	if code, _ := p.backend.requestPath(t, "LOCK", backendPath, lock, p.backend.password); code != http.StatusOK {
		t.Fatalf("holding the apply at its backend lock returned %d", code)
	}
	lockAttempts := p.backend.methodCounts(backendPath)["LOCK"]
	cmd := p.command("apply", "-input=false", "-lock-timeout=15s", "gone.tfplan")
	var log bytes.Buffer
	cmd.Stdout, cmd.Stderr = &log, &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			t.Logf("stopping the interrupted empty apply: %v", errors.Join(cmd.Process.Kill(), cmd.Wait()))
		}
	}()
	if !testwait.Within(t.Context(), 10*time.Second, 10*time.Millisecond, func(context.Context) bool {
		return p.backend.methodCounts(backendPath)["LOCK"] > lockAttempts
	}) {
		t.Fatal("the empty apply did not reach its backend lock")
	}
	// An empty plan can't call Delete. Send the unexpected write on the fake
	// while the real CLI is applying that plan and waiting at its backend lock.
	ctx, cancel := p.readContext()
	defer cancel()
	p.api(ctx, http.MethodDelete, p.path, nil, http.StatusNotFound, http.StatusNoContent)
	p.api(ctx, http.MethodGet, p.path, nil, http.StatusNotFound)
	if code, _ := p.backend.requestPath(t, "UNLOCK", backendPath, lock, p.backend.password); code != http.StatusOK {
		t.Fatalf("releasing the apply's backend lock returned %d", code)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the CLI could not apply its empty destroy plan: %v\n%s", err, &log)
	}
}
