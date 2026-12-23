package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pipelineDestroyCancel404(t *testing.T) { pipelineDestroyAbsence(t, "cancel-404") }
func pipelineDestroyWait404(t *testing.T)   { pipelineDestroyAbsence(t, "wait-404") }
func pipelineDestroyReplacement(t *testing.T) {
	pipelineDestroyAbsence(t, "replacement")
}

func pipelineDestroyAbsence(t *testing.T, scenario string) {
	p := newPipelineRun(t, "absence-"+scenario, false)
	defer p.verifyBackend()
	if scenario == "wait-404" {
		p.configureDestroyWait()
	}
	uid := p.keepTimedOutPipelineCreate("absence-initial", "1s").UID
	p.planAbsenceDestroy("absence-destroy", uid)

	start := p.recorder.mark()
	conflict, cancelled, confirmedAt := false, false, -1
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		conflict = conflict || pipelineResponseIs(resp, http.MethodDelete, p.path, http.StatusConflict)
		cancelled = cancelled || resp.Request.Method == http.MethodPost && resp.Request.URL.Path == p.path+"/cancel"
		if !conflict || (!cancelled && scenario != "wait-404") || confirmedAt >= 0 ||
			!pipelineResponseIs(resp, http.MethodGet, p.path, http.StatusOK) {
			return nil
		}
		row, ok := pipelineRequestRow(resp.Request)
		if !ok {
			return fmt.Errorf("the confirming read %s %s has no recorder row", resp.Request.Method, resp.Request.URL.Path)
		}
		confirmedAt = row
		if scenario == "replacement" {
			return editPipelineResponseBody(resp, showPipelineReplacement)
		}
		return pipelineFixtureError(resp, http.StatusNotFound, "NOT_FOUND", "no such cluster")
	})
	defer p.recorder.setResponseEdit(nil)
	p.apply("absence-destroy")
	p.recorder.setResponseEdit(nil)

	if confirmedAt < start {
		t.Fatal("the destroy absence fixture never fired after the expected operation")
	}
	p.requireAbsenceTrace(start, confirmedAt, scenario)
	if rows := p.state(); len(rows) != 0 {
		t.Fatal("confirmed absence left the destroyed row in state")
	}
}

func (p *pipelineRun) requireAbsenceTrace(start, at int, scenario string) {
	p.t.Helper()
	trace := p.recorder.snapshot()
	wantStatus := http.StatusNotFound
	if scenario == "replacement" {
		wantStatus = http.StatusOK
	}
	if got := trace[at]; got != (pipelineRequest{method: http.MethodGet, path: p.path, status: wantStatus}) {
		p.t.Fatalf("the destroy didn't read after the operation: %v", got)
	}
	p.requireNoWrites(at+1, "destroy after the held cluster was confirmed gone")
	writes := p.recorder.writesSince(start)
	want := []pipelineRequest{{method: http.MethodDelete, path: p.path, status: http.StatusConflict}}
	if scenario != "wait-404" {
		want = append(want, pipelineRequest{method: http.MethodPost, path: p.path + "/cancel", status: http.StatusAccepted})
	}
	p.requireWrites(start, "confirmed absence write order", want...)
	p.t.Logf("confirmed absence: %v then %s", writes, trace[at])
}

func pipelineDeleteWaitIdentity(t *testing.T) {
	p := newPipelineRun(t, "delete-wait-uid", false)
	defer p.verifyBackend()
	p.plan("delete-wait-initial", 0)
	p.apply("delete-wait-initial")
	uid := p.observe().UID
	p.owned[uid] = true
	p.checkState(uid, "active", true)
	p.planAbsenceDestroy("delete-wait-destroy", uid)

	start := p.recorder.mark()
	deleted, replacedAt := false, -1
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		deleted = deleted || pipelineResponseIs(resp, http.MethodDelete, p.path, http.StatusNoContent)
		if !deleted || !pipelineResponseIs(resp, http.MethodGet, p.path, http.StatusOK) {
			return nil
		}
		if row, ok := pipelineRequestRow(resp.Request); ok && replacedAt < 0 {
			replacedAt = row
		}
		return editPipelineResponseBody(resp, showPipelineReplacement)
	})
	defer p.recorder.setResponseEdit(nil)
	p.apply("delete-wait-destroy")
	p.recorder.setResponseEdit(nil)
	if replacedAt < start || len(p.state()) != 0 {
		t.Fatal("a different UID didn't prove the deleted cluster was gone")
	}
	for _, row := range p.recorder.snapshot()[replacedAt:] {
		if row.method == http.MethodGet && strings.HasSuffix(row.path, "/runtime/events") {
			t.Fatalf("the delete poll read another cluster's operation log: %s", row)
		}
	}
	p.requireWrites(start, "delete wait write order", pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusNoContent})
	t.Logf("delete wait observed active replacement UID %s after deleting %s", pipelineForeignUID, uid)
}

func pipelineDirectCancel404(t *testing.T) {
	p := newPipelineRun(t, "direct-cancel-404", false)
	defer p.verifyBackend()
	uid := p.keepTimedOutPipelineCreate("direct-cancel-initial", "1s").UID
	p.planAbsenceDestroy("direct-cancel-destroy", uid)
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if resp.Request.Method == http.MethodPost && resp.Request.URL.Path == p.path+"/cancel" {
			return pipelineFixtureError(resp, http.StatusNotFound, "NOT_FOUND", "fixture: gone")
		}
		return nil
	})
	defer p.recorder.setResponseEdit(nil)
	start := p.recorder.mark()
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", "direct-cancel-destroy.tfplan")
	p.recorder.setResponseEdit(nil)
	p.requireWrites(start, "direct cancel 404 write order",
		pipelineRequest{method: http.MethodDelete, path: p.path, status: http.StatusConflict},
		pipelineRequest{method: http.MethodPost, path: p.path + "/cancel", status: http.StatusNotFound})
	p.checkFailedApply("direct-cancel-destroy", out, code, 0)
	p.requireNoManagedState()
}

func showPipelineReplacement(row map[string]any) {
	row["uid"] = pipelineForeignUID
	row["state"] = "active"
}

func (p *pipelineRun) configureDestroyWait() {
	p.t.Helper()
	path := filepath.Join(p.dir, "main.tf")
	config, err := os.ReadFile(path)
	if err != nil {
		p.t.Fatal(err)
	}
	const anchor = "  adopt_only        = var.adopt_only\n"
	if strings.Count(string(config), anchor) != 1 {
		p.t.Fatal("couldn't locate the cluster resource's adopt_only setting")
	}
	writeFile(p.t, path, strings.Replace(string(config), anchor, anchor+"  on_destroy_busy   = \"wait\"\n", 1))
}

func (p *pipelineRun) keepTimedOutPipelineCreate(label, timeout string) *pipelineCluster {
	p.t.Helper()
	p.addEnv("TF_VAR_display_name", neverSettles)
	p.addEnv("TF_VAR_create_timeout", timeout)
	p.plan(label, 0)
	out := p.applyExpect(label, 1)
	mustSay(p.t, "timed-out create", out, "is still being created")
	p.requireOnlyActivePostcondition("timed-out create", out)
	row := p.observe()
	p.owned[row.UID] = true
	p.checkState(row.UID, "creating", true)
	return row
}

func (p *pipelineRun) planAbsenceDestroy(label, uid string) {
	p.t.Helper()
	if uid == pipelineForeignUID {
		p.t.Fatal("the replacement fixture must use a different UID from the held cluster")
	}
	p.cleanupOnlyUID = uid
	p.adopt()
	p.checkHeldUID(uid, true)
	p.planDestroy(label, uid)
}
