package acceptance

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testwait"
)

const pipelineCreateFailed = "The platform failed the cluster create"

func pipelineLateCreateFailure(t *testing.T) {
	p := newPipelineRun(t, "late-create-failure")
	defer p.verifyBackend()
	p.addEnv("TF_VAR_create_timeout", "3m")
	p.recorder.failFirstCreate(p.name)
	config, vars := p.failedInputs()
	fixture := pipelineInitialFailure{refuseFirstRead: true}
	out := p.applyInitialFailure("late-failure-initial", &fixture)
	mustSay(t, "late failure initial apply", out, "Warning: Could not confirm the cluster after create", "403")
	if !fixture.refused {
		t.Fatal("the late failure fixture didn't refuse the first create read")
	}
	failed := p.originalTimedFailure(&fixture)
	p.checkHeldUID(failed.UID)
	p.requireCreateProvenance(p.pipelineCreateRecord(), failed.UID, fixture.execution)

	p.planTimedFailureWait("late-failure-wait", failed.UID)
	p.applyTimedFailureWait("late-failure-wait", failed)
	p.requireFailedInputs(config, vars)
	p.replaceFailed(failed)
	p.requireCreates(2)
	if p.recorder.failedCreates() != 1 {
		t.Fatal("the late failure rewrite didn't affect exactly one POST")
	}
}

func pipelineTimeoutThenFailed(t *testing.T) {
	p := newPipelineRun(t, "timeout-then-failed")
	defer p.verifyBackend()
	p.addEnv("TF_VAR_create_timeout", "2m20s")
	p.addEnv("TF_VAR_display_name", createFails)
	config, vars := p.failedInputs()
	fixture := pipelineInitialFailure{mask: true}
	p.applyMaskedFailure("timeout-failed-initial", &fixture)
	failed := p.originalTimedFailure(&fixture)
	p.checkState(failed.UID, "creating")
	p.requireCreateProvenance(p.pipelineCreateRecord(), failed.UID, fixture.execution)

	// The create timeout is longer than the failure window, so the next plan
	// has the proof already.
	p.requireFailedInputs(config, vars)
	p.planFailedReplacement("timeout-failed-replace", failed)
	start := p.recorder.mark()
	out := p.applyExpect("timeout-failed-replace", 1)
	p.requireReplacementOrder(start)
	// The unchanged display marker also fails the replacement in this scenario.
	p.requireFailedCreateWarning("failed replacement", out)
	replacement := p.observe()
	p.requireNewCreate(failed.UID, replacement)
	p.checkRecordedFailure(replacement)
	p.finishTimedReplacement(replacement.UID, "failed")
}

// pipelineInitialFailure scripts only the first saved apply. Until it ends,
// the recorder owns these fields. Removing the edit synchronizes the snapshot.
type pipelineInitialFailure struct {
	refuseFirstRead bool
	mask            bool
	omitExecution   bool
	refused         bool
	maskedPolls     int
	uid             string
	execution       string
}

func (f *pipelineInitialFailure) edit(path string, resp *http.Response) error {
	if pipelineResponseIs(resp, http.MethodPost, clusterCollection, http.StatusCreated) {
		return editPipelineResponseBody(resp, func(row map[string]any) {
			f.uid = pipelineString(row["uid"])
			op := pipelineOperation(row)
			f.execution = pipelineString(op["executionId"])
			if f.omitExecution {
				delete(op, "executionId")
			}
		})
	}
	if f.refuseFirstRead && !f.refused && pipelineResponseIs(resp, http.MethodGet, path, http.StatusOK) {
		f.refused = true
		return pipelineFixtureError(resp, http.StatusForbidden, "PERMISSION_DENIED", "fixture: refused first read")
	}
	if f.mask {
		return editClusterRead(resp, path, f.maskFailure)
	}
	return nil
}

func (f *pipelineInitialFailure) maskFailure(row map[string]any) int {
	delete(row, "stateReason")
	delete(row, "stateMessage")
	row["state"] = "creating"
	row["operation"] = map[string]any{
		"executionId": f.execution, "status": "running", "startedAt": pipelineOperation(row)["startedAt"],
	}
	f.maskedPolls++
	return http.StatusOK
}

func (p *pipelineRun) applyInitialFailure(label string, fixture *pipelineInitialFailure) string {
	p.t.Helper()
	start := p.recorder.mark()
	_, plan := p.plan(label, 0)
	p.requireActions(label, plan, "create")
	p.onlyChange(plan)
	p.requireNoWrites(start, label+" plan")
	p.recorder.setResponseEdit(func(resp *http.Response) error { return fixture.edit(p.path, resp) })
	defer p.recorder.setResponseEdit(nil)
	out := p.applyExpect(label, 1)
	p.requireOnlyActivePostcondition(label, out)
	return out
}

func (p *pipelineRun) applyMaskedFailure(label string, fixture *pipelineInitialFailure) {
	p.t.Helper()
	out := p.applyInitialFailure(label, fixture)
	mustSay(p.t, label, out, "Warning: The cluster is still being created")
	if fixture.maskedPolls == 0 {
		p.t.Fatal("the masked create never polled while creating")
	}
}

func (p *pipelineRun) originalTimedFailure(f *pipelineInitialFailure) *pipelineCluster {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var row *pipelineCluster
	if !testwait.Until(ctx, 100*time.Millisecond, func() bool {
		row = p.read(ctx)
		return row != nil && row.State == "failed"
	}) {
		p.t.Fatal("the original create didn't reach failed within 5 seconds")
	}
	if row.UID == "" || row.UID != f.uid || f.execution == "" || row.Operation.ExecutionID != f.execution || row.Operation.Status != "failed" {
		p.t.Fatalf("original create didn't settle failed: POST UID %q execution %q, failed GET UID %q operation %+v",
			f.uid, f.execution, row.UID, row.Operation)
	}
	p.ownCreated(row.UID)
	p.failureCompletion(row)
	p.requireCreates(1)
	return row
}

func (p *pipelineRun) failureCompletion(failed *pipelineCluster) time.Time {
	p.t.Helper()
	completed, err := time.Parse(time.RFC3339Nano, failed.Operation.CompletedAt)
	if err != nil || completed.IsZero() {
		p.t.Fatalf("failed execution %q has no usable completion: %q", failed.Operation.ExecutionID, failed.Operation.CompletedAt)
	}
	return completed
}

func (p *pipelineRun) planTimedFailureWait(label, uid string) string {
	p.t.Helper()
	start := p.recorder.mark()
	out, plan := p.plan(label, 0)
	p.requireActions(label, plan, "update")
	before := asObject(p.onlyChange(plan).Change.Before)
	if before["uid"] != uid {
		p.t.Fatalf("%s didn't plan to update the held UID %s: %v", label, uid, before)
	}
	p.requireNoWrites(start, label+" plan")
	return out
}

func (p *pipelineRun) applyTimedFailureWait(label string, failed *pipelineCluster) {
	p.t.Helper()
	start := p.recorder.mark()
	out := p.applyExpect(label, 1)
	if want := []string{"Error: " + pipelineCreateFailed, "Error: Resource postcondition failed"}; !slices.Equal(pipelineErrors.FindAllString(out, -1), want) {
		p.t.Errorf("%s didn't fail with the create failure and the active postcondition:\n%s", label, out)
	}
	mustSay(p.t, label, out, "RESERVATION_FAILED", "the next plan replaces the cluster while it's still `failed`")
	mustNotSay(p.t, label, out, "Provider produced inconsistent result")
	// The first POST rewrite can leave display drift for a saved update to fix.
	for _, row := range p.recorder.writesSince(start) {
		if row.method != http.MethodPatch || row.path != p.path {
			p.t.Fatalf("%s wrote outside the held cluster's metadata: %s", label, row)
		}
	}
	p.checkRecordedFailure(failed)
}

func (p *pipelineRun) checkRecordedFailure(failed *pipelineCluster) {
	p.t.Helper()
	p.checkState(failed.UID, "failed")
	mark := p.pipelineCreateRecord()
	completed := p.failureCompletion(failed)
	if mark.UID != failed.UID || mark.Execution != failed.Operation.ExecutionID || !mark.CompletedAt.Equal(completed) || !mark.TokenSent {
		p.t.Fatalf("recorded failed create = %+v, want UID %s, original execution %q, completion %s and token sent",
			mark, failed.UID, failed.Operation.ExecutionID, completed.Format(time.RFC3339Nano))
	}
	p.t.Logf("recorded failed create UID %s, execution %s, completion %s", mark.UID, mark.Execution, mark.CompletedAt.Format(time.RFC3339Nano))
}

func (p *pipelineRun) requireFailedCreateWarning(label, out string) {
	p.t.Helper()
	p.requireOnlyActivePostcondition(label, out)
	mustSay(p.t, label, out, "Warning: "+pipelineCreateFailed, "RESERVATION_FAILED")
	mustNotSay(p.t, label, out, "Provider produced inconsistent result")
}

func (p *pipelineRun) requireNewCreate(oldUID string, row *pipelineCluster) {
	p.t.Helper()
	if row.UID == oldUID || row.UID == "" {
		p.t.Fatalf("replacement UID = %q, want a new UID instead of %s", row.UID, oldUID)
	}
	p.ownCreated(row.UID)
}

func (p *pipelineRun) finishTimedReplacement(uid, state string) {
	p.t.Helper()
	p.adoptWithoutRuntimeReads()
	p.checkState(uid, state)
	if replacement := p.observe(); replacement.UID != uid || replacement.State != state {
		p.t.Fatalf("adoption kept platform UID %s in %q, want UID %s in %q", replacement.UID, replacement.State, uid, state)
	}
	p.destroy(uid)
	p.require404()
	p.requireCreates(2)
}
