package acceptance

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"time"
)

func pipelineLaterExecutionFirstObserved(t *testing.T) {
	p := newPipelineRun(t, "later-execution")
	defer p.verifyBackend()
	defer p.recorder.setResponseEdit(nil)
	var original, activeExecution string
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPost, clusterCollection, http.StatusCreated) {
			return editPipelineResponseBody(resp, func(row map[string]any) {
				op := pipelineOperation(row)
				original = pipelineString(op["executionId"])
				delete(op, "executionId")
			})
		}
		return editClusterRead(resp, p.path, func(row map[string]any) int {
			op := pipelineOperation(row)
			switch row["state"] {
			case "creating":
				delete(op, "executionId")
			case "active":
				activeExecution = pipelineString(op["executionId"])
				row["state"], row["stateReason"], row["stateMessage"] = "failed", "RESERVATION_FAILED", "injected later operation failed"
				op["executionId"], op["status"], op["completedAt"] = "later-operation", "failed", "2026-09-21T00:20:01Z"
				delete(op, "stages") // Remove the create stages to simulate a later operation.
			}
			return http.StatusOK
		})
	})
	p.plan("later-execution-initial", 0)
	out := p.applyExpect("later-execution-initial", 1)
	p.requireOnlyActivePostcondition("later operation failure", out)
	uid := p.observe().UID
	p.ownCreated(uid)
	p.checkState(uid, "failed")
	p.requireCreates(1)
	if original == "" || activeExecution != original || original == "later-operation" {
		t.Fatalf("the later operation fixture didn't reach fake active on the original execution: create=%q, active=%q", original, activeExecution)
	}
	mark := p.pipelineCreateRecord()
	if mark.Execution != "" || !mark.CompletedAt.IsZero() {
		t.Fatalf("a later operation supplied the create execution ID: execution=%q, completion=%v", mark.Execution, mark.CompletedAt)
	}
	p.requireCreateProvenance(mark, uid, "")
	t.Logf("later execution: upstream active on %q, injected later-operation, held UID %s has no create execution or completion", original, uid)
	_, plan := p.plan("later-execution-retry", 0)
	p.requireActions("a later operation's failure", plan, "update")
	p.recorder.setResponseEdit(nil)
	p.adopt()
	p.destroy(uid)
}

func pipelineUnprovenFirstUID(t *testing.T) {
	p := newPipelineRun(t, "unproven-uid")
	defer p.verifyBackend()
	defer p.recorder.setResponseEdit(nil)
	start := p.recorder.mark()
	p.plan("unproven-uid", 0)
	var createdUID string
	seen := false
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPost, clusterCollection, http.StatusCreated) {
			return editPipelineResponseBody(resp, func(row map[string]any) {
				createdUID = pipelineString(row["uid"])
				delete(row, "uid")
			})
		}
		return editClusterRead(resp, p.path, func(row map[string]any) int {
			seen = true
			showPipelineReplacement(row)
			row["tags"] = map[string]string{}
			return http.StatusOK
		})
	})
	// The 201 names no UID, so the create reads the cluster back at once rather
	// than take the ID-only answer at its word and find out at the first poll.
	// That read carries no create token, and ADR 0004 says an object with
	// missing or mismatched ownership evidence requires import. So this refusal
	// gives the `adopt_uid` line for the UID that it read, which is why it isn't
	// held to requireNoManualRecovery. The next apply with the same configuration
	// still recovers with no manual step, and is.
	out := p.expect(1, "apply", "-input=false", "unproven-uid.tfplan")
	p.recorder.setResponseEdit(nil)
	original := p.observe().UID
	p.ownCreated(original)
	if !seen || createdUID != original || original == pipelineForeignUID {
		t.Fatalf("first poll fixture didn't show another UID after creating %s: seen=%t, platform UID=%s", createdUID, seen, original)
	}
	// The 201 named no UID, so the read that finds another UID without the
	// token refuses the object.
	mustSay(t, "unproven first UID", out, "answered without a resource UID",
		"cannot exactly match the `create_token`", "If nothing else manages it, put this line in the resource, and apply again.",
		`adopt_uid = "`+pipelineForeignUID+`"`)
	p.requireNoManagedState()
	t.Log("state after the first poll refusal: no managed instance")
	_, plan := p.plan("unproven-uid-again", 0)
	p.requireActions("same-configuration recovery after the first poll refusal", plan, "create")
	out = p.applyExpect("unproven-uid-again", 0)
	mustSay(t, "same-configuration recovery", out, "exists from an earlier apply")
	p.requireCreateStatuses(start, http.StatusCreated)
	p.checkHeldUID(original)
	p.adopt()
	p.destroy(original)
}

func pipelineResumeReadForbidden(t *testing.T) {
	p := newPipelineRun(t, "resume-forbidden")
	defer p.verifyBackend()
	row := p.keepTimedOutPipelineCreate("resume-forbidden-initial", "2s")
	uid, execution := row.UID, row.Operation.ExecutionID
	if execution == "" {
		t.Fatal("the kept cluster didn't report its original execution")
	}
	p.requireCreateProvenance(p.pipelineCreateRecord(), uid, execution)
	_, plan := p.plan("resume-forbidden", 0)
	p.requireActions("the kept create's resume", plan, "update")

	reads := 0
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodGet, p.path, http.StatusOK) {
			reads++
			if reads == 2 {
				return pipelineFixtureError(resp, http.StatusForbidden, "PERMISSION_DENIED", "fixture: refused")
			}
		}
		return nil
	})
	defer p.recorder.setResponseEdit(nil)
	start := p.recorder.mark()
	out := p.applyExpect("resume-forbidden", 1)
	p.recorder.setResponseEdit(nil)
	p.requireNoWrites(start, "forbidden resume read")
	var statuses []int
	for _, request := range p.recorder.snapshot()[start:] {
		if request.method == http.MethodGet && request.path == p.path {
			statuses = append(statuses, request.status)
		}
	}
	if len(statuses) < 2 || statuses[0] != http.StatusOK || statuses[1] != http.StatusForbidden {
		t.Fatalf("resume object reads = %v, want 200 then 403", statuses)
	}
	mustSay(t, "403 on the resume poll", out, "Could not finish waiting for the cluster's create", "403")
	mustNotSay(t, "403 on the resume poll", out, "create failed")
	p.checkState(uid, "creating")
	p.requireCreateProvenance(p.pipelineCreateRecord(), uid, execution)
}

func pipelineMissingCompletion(t *testing.T) {
	p := newPipelineRun(t, "no-completion")
	defer p.verifyBackend()
	p.addEnv("TF_VAR_create_timeout", "2s")
	p.recorder.failFirstCreate(p.name)
	fixture := missingCompletionFixture{masked: true}
	p.recorder.setResponseEdit(fixture.edit(p.path))
	defer p.recorder.setResponseEdit(nil)
	p.plan("no-completion-initial", 0)
	out := p.applyExpect("no-completion-initial", 1)
	mustSay(t, "masked create", out, "is still being created")
	p.requireOnlyActivePostcondition("masked create", out)
	p.recorder.setResponseEdit(nil)
	fixture.masked = false
	p.recorder.setResponseEdit(fixture.edit(p.path))
	row := p.wait("failed")
	uid, execution := row.UID, fixture.execution
	p.ownCreated(uid)
	if execution == "" || row.Operation.ExecutionID != execution || row.Operation.Status != "failed" || row.Operation.CompletedAt != "" {
		t.Fatalf("the fixture didn't fail the original create without a completion time: create=%q, operation=%+v", execution, row.Operation)
	}
	p.checkState(uid, "creating")
	p.requireCreateProvenance(p.pipelineCreateRecord(), uid, execution)
	t.Logf("failed operation %q matches the original create and reports no completion", execution)
	p.retryWithoutCompletion(uid, execution)
}

func (p *pipelineRun) retryWithoutCompletion(uid, execution string) {
	p.t.Helper()
	out, plan := p.plan("no-completion-retry", 0)
	p.requireActions("plan without a completion time", plan, "update")
	mustNotSay(p.t, "plan without a completion time", out, "the next plan replaces the cluster")
	out = p.applyExpect("no-completion-retry", 1)
	mark := p.pipelineCreateRecord()
	if !mark.CompletedAt.IsZero() {
		p.t.Fatalf("the apply without a completion time recorded a failed create: execution=%q, completion=%v", mark.Execution, mark.CompletedAt)
	}
	p.requireCreateProvenance(mark, uid, execution)
	mustNotSay(p.t, "apply without a completion time", out, "the next plan replaces the cluster")
	_, plan = p.plan("no-completion-again", 0)
	p.requireActions("next plan without a completion time", plan, "update")
	p.t.Log("no completion time: no replacement promised or recorded, pending create kept")
}

type missingCompletionFixture struct {
	masked    bool
	execution string
}

func (f *missingCompletionFixture) edit(path string) func(*http.Response) error {
	return func(resp *http.Response) error {
		if pipelineResponseIs(resp, http.MethodPost, clusterCollection, http.StatusCreated) {
			return editPipelineResponseBody(resp, func(row map[string]any) {
				f.execution = pipelineString(pipelineOperation(row)["executionId"])
			})
		}
		return editClusterRead(resp, path, func(row map[string]any) int {
			if f.masked {
				row["state"] = "creating"
				row["operation"] = map[string]any{"executionId": f.execution, "status": "running"}
			} else {
				delete(pipelineOperation(row), "completedAt")
			}
			return http.StatusOK
		})
	}
}

func pipelineOperation(row map[string]any) map[string]any {
	if op, ok := row["operation"].(map[string]any); ok {
		return op
	}
	op := map[string]any{}
	row["operation"] = op
	return op
}

type pipelineCreateMark struct {
	UID         string    `json:"uid"`
	Execution   string    `json:"execution"`
	CompletedAt time.Time `json:"completedAt"`
	TokenSent   bool      `json:"tokenSent"`
}

func (p *pipelineRun) pipelineCreateRecord() pipelineCreateMark {
	p.t.Helper()
	private := p.privateState(clusterType + ".test")
	var mark pipelineCreateMark
	if err := json.Unmarshal(private["cluster_create"], &mark); err != nil {
		p.t.Fatalf("reading the private create record: %v", err)
	}
	return mark
}

func (p *pipelineRun) requireCreateProvenance(mark pipelineCreateMark, uid, execution string) {
	p.t.Helper()
	if mark.UID != uid || mark.Execution != execution || !mark.TokenSent || !mark.CompletedAt.IsZero() {
		p.t.Fatalf("private create record = %+v, want held UID %s, execution %q, token sent and no completion", mark, uid, execution)
	}
}

func (p *pipelineRun) requireCreateStatuses(start int, want ...int) {
	p.t.Helper()
	var got []int
	for _, row := range p.recorder.writesSince(start) {
		if row.method == http.MethodPost && row.path == clusterCollection {
			got = append(got, row.status)
		}
	}
	if !slices.Equal(got, want) {
		p.t.Fatalf("create and token recovery POST statuses = %v, want %v", got, want)
	}
	p.t.Logf("create and token recovery POST statuses: %v", got)
}
