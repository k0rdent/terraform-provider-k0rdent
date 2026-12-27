package acceptance

import (
	"context"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAccPipeline_CreateFails(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	modes := failedCreateModes(t)
	t.Run("adopt-destroy", func(t *testing.T) { pipelineFailedBase(t, modes, false) })
	t.Run("replace-destroy", func(t *testing.T) { pipelineFailedBase(t, modes, true) })
	if realAPI {
		return
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"resume-missing-uid", pipelineResumeMissingUID},
		{"resume-missing-state", pipelineResumeMissingState},
		{"identity-refresh", pipelineIdentityRefresh},
		{"identity-apply", pipelineIdentityApply},
		{"identity-drift", pipelineIdentityDrift},
		{"create-omitted-uid", pipelineCreateOmittedUID},
		{"adopt-omitted-uid", pipelineAdoptOmittedUID},
		{"adopt-readback-omitted-uid", pipelineAdoptReadbackOmittedUID},
		{"failed-readback-other-uid", pipelineFailedOtherUID},
		{"failed-readback-missing-uid", pipelineFailedMissingUID},
		{"destroy-cancel-404", pipelineDestroyCancel404},
		{"destroy-wait-404", pipelineDestroyWait404},
		{"destroy-replacement", pipelineDestroyReplacement},
		{"delete-wait-identity", pipelineDeleteWaitIdentity},
		{"later-execution-first-observed", pipelineLaterExecutionFirstObserved},
		{"direct-cancel-404", pipelineDirectCancel404},
		{"unproven-first-uid", pipelineUnprovenFirstUID},
		{"resume-read-forbidden", pipelineResumeReadForbidden},
		{"missing-completion", pipelineMissingCompletion},
		{"failed-resume-identity", func(t *testing.T) { pipelineFailedResumeIdentity(t, false) }},
		{"failed-resume-drift", pipelineFailedResumeDrift},
		{"failed-resume-drift-foreign-uid", func(t *testing.T) { pipelineFailedResumeIdentity(t, true) }},
		{"update-tag-identity", pipelineUpdateTagIdentity},
		{"update-preflight-403", func(t *testing.T) { pipelineUpdateReadError(t, 1) }},
		{"update-post-write-403", func(t *testing.T) { pipelineUpdateReadError(t, 3) }},
		{"resume-confirm-foreign-uid", func(t *testing.T) { pipelineResumeConfirmRefusal(t, http.StatusOK) }},
		{"resume-confirm-404", func(t *testing.T) { pipelineResumeConfirmRefusal(t, http.StatusNotFound) }},
		{"metadata-read-error-after-write", pipelineMetadataReadErrorAfterWrite},
		{"late-create-failure", pipelineLateCreateFailure},
		{"timeout-then-failed", pipelineTimeoutThenFailed},
		{"short-timeout-late-failure", func(t *testing.T) { pipelineShortTimeoutLateFailure(t, false) }},
		{"short-timeout-execution-from-poll", func(t *testing.T) { pipelineShortTimeoutLateFailure(t, true) }},
		{"platform-clock-behind", func(t *testing.T) { pipelineSkewedPlatformClock(t, -5*time.Minute) }},
		{"platform-clock-ahead", func(t *testing.T) { pipelineSkewedPlatformClock(t, 5*time.Minute) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tc.run(t)
		})
	}
}

func pipelineFailedBase(t *testing.T, modes failedCreateMode, replace bool) {
	t.Helper()
	if !realAPI {
		t.Parallel()
	}
	if replace && modes.pool != "" {
		skipTest(t, "the failed-create pool override covers adopt and destroy only, replacement requires capacity to return with identical inputs")
	}
	id := "fail-adopt"
	if replace {
		id = "fail-retry"
	}
	p := newPipelineRun(t, id, false)
	defer p.verifyBackend()
	modes.configure(p)
	config, vars := p.failedInputs()
	failed := p.failFirstApply(modes)
	uid, state, creates := failed.UID, "failed", 1
	if replace {
		p.requireFailedInputs(config, vars)
		uid, state, creates = p.replaceFailed(failed), "active", 2
	}
	p.adoptWithoutRuntimeReads()
	p.checkState(uid, state, true)
	if got := p.observe().UID; got != uid {
		t.Fatalf("adoption changed platform UID from %s to %s", uid, got)
	}
	p.destroy(1, uid)
	p.require404()
	p.requireCreates(creates + modes.fixtureCreates())
}

func (p *pipelineRun) failFirstApply(modes failedCreateMode) *pipelineCluster {
	p.t.Helper()
	if !realAPI {
		p.recorder.failFirstCreate(p.name)
	}
	if modes.blocker {
		remove := p.startCapacityBlocker()
		defer remove()
	}
	start := p.recorder.mark()
	_, plan := p.plan("fail", 0)
	p.requireActions("initial failed create", plan, "create")
	p.failedKeyedChange(plan)
	p.requireNoWrites(start, "initial create plan")
	out := p.applyExpect("fail", 1)
	row := p.observe()
	p.owned[row.UID] = true
	if row.State != "failed" || row.StateReason == "" {
		p.t.Fatalf("failed create platform state = %q, reason = %q", row.State, row.StateReason)
	}
	if (modes.blocker || modes.pool != "") && row.StateReason != "INSUFFICIENT_CAPACITY" {
		p.t.Fatalf("live create failed for %q, want INSUFFICIENT_CAPACITY", row.StateReason)
	}
	p.requireOnlyActivePostcondition("failed create", out)
	mustSay(p.t, "failed create platform diagnostic", out, "Warning: The platform failed the cluster create", row.StateReason)
	p.checkState(row.UID, "failed", true)
	if !realAPI && p.recorder.failedCreates() != 1 {
		p.t.Fatal("the recorder didn't rewrite exactly the first create POST")
	}
	return row
}

func (p *pipelineRun) replaceFailed(failed *pipelineCluster) string {
	p.t.Helper()
	p.waitForKindCapacity()
	start := p.recorder.mark()
	p.planFailedReplacement("replace", failed)
	out, code := p.runUnthrottled(func() { p.planFailedReplacement("replace", failed) }, "apply", "-input=false", "replace.tfplan")
	p.requireReplacementOrder(start)
	p.checkFailedApply("replace", out, code, 0)
	row := p.observe()
	if row.UID == failed.UID || row.State != "active" {
		p.t.Fatalf("replacement reached UID %s in %s, want a new active UID", row.UID, row.State)
	}
	p.owned[row.UID] = true
	p.checkState(row.UID, "active", true)
	return row.UID
}

func (p *pipelineRun) waitForKindCapacity() {
	p.t.Helper()
	address := os.Getenv("ACC_REAL_PIPELINE_KIND_CAPACITY_URL")
	if address == "" {
		return
	}
	endpoint, err := url.Parse(address)
	if err != nil || endpoint.Scheme != "http" || endpoint.User != nil || !net.ParseIP(endpoint.Hostname()).IsLoopback() {
		p.t.Fatal("the kind capacity probe needs a loopback HTTP endpoint")
	}
	ctx, cancel := context.WithTimeout(p.t.Context(), 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		p.t.Fatal(err)
	}
	response, err := harnessHTTP.Do(request)
	if err != nil {
		p.t.Fatalf("checking claimable kind hosts: %v", err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		p.t.Fatalf("the kind capacity probe returned HTTP %d before all six hosts were claimable", response.StatusCode)
	}
	p.t.Log("all six reserved fixture hosts are claimable")
}

func (p *pipelineRun) planFailedReplacement(label string, failed *pipelineCluster) {
	p.t.Helper()
	start := p.recorder.mark()
	out, plan := p.plan(label, 0)
	p.requireActions("failed UID replacement", plan, "delete+create")
	change := pipelineManagedChanges(plan)[0]
	before, ok := change.Change.Before.(map[string]any)
	if !ok || before["uid"] != failed.UID || change.Address != p.keyedAddress() {
		p.t.Fatalf("replacement targets %s before %v, want %s UID %s", change.Address, before, p.keyedAddress(), failed.UID)
	}
	mustSay(p.t, "replacement plan", out, failed.UID, "after its create failed", failed.StateReason)
	p.requireNoWrites(start, "replacement plan")
}

func (p *pipelineRun) requireReplacementOrder(start int) {
	p.t.Helper()
	writes := p.recorder.writesSince(start)
	p.t.Logf("replacement writes: %v", writes)
	var got []string
	for _, row := range writes {
		got = append(got, row.method+" "+row.path)
	}
	want := []string{"DELETE " + p.path, "POST " + clusterCollection}
	if !slices.Equal(got, want) {
		p.t.Errorf("replacement write order: got %v, want %v", got, want)
	}
}

func (p *pipelineRun) failedInputs() (string, map[string]string) {
	p.t.Helper()
	raw, err := os.ReadFile(filepath.Join(p.dir, "main.tf"))
	if err != nil {
		p.t.Fatal(err)
	}
	vars := make(map[string]string)
	for _, entry := range append(os.Environ(), p.env...) {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "TF_VAR_") {
			vars[key] = value
		}
	}
	return string(raw), vars
}

func (p *pipelineRun) requireFailedInputs(config string, vars map[string]string) {
	p.t.Helper()
	current, inputs := p.failedInputs()
	if current != config || !maps.Equal(inputs, vars) {
		p.t.Fatal("replacement didn't use byte-identical configuration and TF_VAR inputs")
	}
}

func (p *pipelineRun) require404() {
	p.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	p.api(ctx, http.MethodGet, p.path, nil, http.StatusNotFound)
}

func (p *pipelineRun) adoptWithoutRuntimeReads() {
	p.t.Helper()
	start := p.recorder.mark()
	p.adopt()
	p.requireNoRuntimeReads(start)
}

func (p *pipelineRun) requireNoRuntimeReads(start int) {
	p.t.Helper()
	for _, row := range p.recorder.snapshot()[start:] {
		if row.path == p.path+"/runtime/events" {
			p.t.Fatalf("adoption read runtime events: %s", row)
		}
	}
}

var pipelineErrors = regexp.MustCompile(`Error: [^\r\n]+`)

func (p *pipelineRun) requireOnlyActivePostcondition(step, out string) {
	p.t.Helper()
	if !slices.Equal(pipelineErrors.FindAllString(out, -1), []string{"Error: Resource postcondition failed"}) {
		p.t.Errorf("%s didn't fail only on the active postcondition:\n%s", step, out)
	}
	mustSay(p.t, step, out, "The cluster isn't active.")
}

func (p *pipelineRun) keyedAddress() string {
	return clusterType + ".test[" + strconv.Quote(p.name) + "]"
}

func (p *pipelineRun) checkFailedApply(label, out string, got, want int) {
	p.t.Helper()
	p.t.Logf("apply %s.tfplan exited %d\n%s", label, got, out)
	p.requireNoManualRecovery("apply "+label, out)
	if got != want {
		p.t.Fatalf("apply %s.tfplan exited %d, want %d", label, got, want)
	}
}
