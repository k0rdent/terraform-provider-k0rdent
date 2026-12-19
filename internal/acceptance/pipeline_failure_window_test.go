package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

const pipelineFailureWindow = 120 * time.Second

func pipelineShortTimeoutLateFailure(t *testing.T, omitExecution bool) {
	id := "short-failure-window"
	if omitExecution {
		id = "short-poll-execution"
	}
	p := newPipelineRunWithMirror(t, id, false, &pipelineReleaseMirror)
	defer p.verifyBackend()
	p.addEnv("TF_VAR_create_timeout", "2s")
	p.recorder.failFirstCreate(p.name)
	config, vars := p.failedInputs()
	fixture := pipelineInitialFailure{mask: true, omitExecution: omitExecution}
	p.applyMaskedFailure("short-initial", &fixture)

	clock := &pipelineFailureClock{path: p.path}
	p.recorder.setResponseEdit(clock.edit)
	defer p.recorder.setResponseEdit(nil)
	failed := p.originalTimedFailure(&fixture)
	p.checkState(failed.UID, "creating", true)
	p.requireCreateProvenance(p.pipelineCreateRecord(), failed.UID, fixture.execution)
	t.Logf("pending create UID %s, execution %s, POST omitted execution: %t", failed.UID, fixture.execution, omitExecution)

	p.checkInsideFailureWindow(clock, failed)
	p.checkAfterFailureWindow(clock, failed)
	p.requireFailedInputs(config, vars)
	p.replaceAfterShortTimeout(failed)
	if p.recorder.failedCreates() != 1 {
		t.Fatal("the short timeout failure rewrite didn't affect exactly one POST")
	}
}

func (p *pipelineRun) checkInsideFailureWindow(clock *pipelineFailureClock, failed *pipelineCluster) {
	p.t.Helper()
	out := p.planTimedFailureWait("short-inside", failed.UID)
	mustSay(p.t, "inside-window plan", out, "The next normal plan can replace it if the failure policy allows replacement.", "The original non-cancelled execution, UID, completion time and failed state must still match.")
	start := p.recorder.mark()
	began := time.Now()
	out = p.applyExpect("short-inside", 1)
	done := time.Now()
	first, last := clock.samples(p.recorder)
	age := first.ageAt(done)
	p.logFailureClock("inside-window apply", last, age)
	if !last.seen.After(began) || !last.completed.Equal(p.failureCompletion(failed)) {
		p.t.Fatal("the inside-window CLI apply didn't read the original failure's Date and completion")
	}
	p.t.Logf("inside-window CLI apply took %s", done.Sub(began).Round(time.Millisecond))
	if age >= pipelineFailureWindow || last.date.Sub(last.completed) >= pipelineFailureWindow {
		p.t.Fatalf("the window passed before the inside-window CLI apply returned (platform age %s, elapsed age %s)", last.date.Sub(last.completed), age)
	}
	p.checkState(failed.UID, "failed", true)
	mark := p.pipelineCreateRecord()
	if !mark.CompletedAt.IsZero() {
		p.t.Fatalf("inside-window apply recorded failed create completion %s before 120s elapsed", mark.CompletedAt.Format(time.RFC3339Nano))
	}
	p.requireCreateProvenance(mark, failed.UID, failed.Operation.ExecutionID)
	p.requireNoWrites(start, "inside-window apply")
	if errs := pipelineErrors.FindAllString(out, -1); len(errs) == 0 || errs[0] != "Error: The platform failed the cluster create" {
		p.t.Fatalf("inside-window apply didn't fail on the provisional failure:\n%s", out)
	}
	mustSay(p.t, "inside-window apply", out, "Plan again with the same configuration")
}

func (p *pipelineRun) checkAfterFailureWindow(clock *pipelineFailureClock, failed *pipelineCluster) {
	p.t.Helper()
	first, _ := clock.samples(p.recorder)
	deadline := first.seen.Add(pipelineFailureWindow + 2*time.Second - first.date.Sub(first.completed))
	wait := time.NewTimer(time.Until(deadline))
	defer wait.Stop()
	p.t.Logf("waiting until %s for the failure window to pass", deadline.Format(time.RFC3339Nano))
	select {
	case <-wait.C:
	case <-p.t.Context().Done():
		p.t.Fatal("the test ended before the failure window passed")
	}
	began := time.Now()
	p.planTimedFailureWait("short-after", failed.UID)
	_, last := clock.samples(p.recorder)
	age := first.ageAt(time.Now())
	p.logFailureClock("after-window plan", last, age)
	if !last.seen.After(began) || !last.completed.Equal(p.failureCompletion(failed)) {
		p.t.Fatal("the after-window CLI plan didn't read the original failure's Date and completion")
	}
	if age < pipelineFailureWindow || last.date.Sub(last.completed) < pipelineFailureWindow {
		p.t.Fatalf("after-window plan ran inside the window (platform age %s, elapsed age %s)", last.date.Sub(last.completed), age)
	}
	elapsed := p.applyTimedFailureWait("short-after", failed)
	p.t.Logf("after-window CLI apply took %s", elapsed.Round(time.Millisecond))
	if elapsed >= 60*time.Second {
		p.t.Fatalf("after-window CLI apply took %s, want less than 60s", elapsed)
	}
}

func (p *pipelineRun) replaceAfterShortTimeout(failed *pipelineCluster) {
	p.t.Helper()
	p.planFailedReplacement("short-replace", failed)
	start := p.recorder.mark()
	out, code := p.runUnthrottled(func() {}, "apply", "-input=false", "short-replace.tfplan")
	p.requireReplacementOrder(start)
	if code == 1 {
		p.checkFailedApply("short-replace", out, code, 1)
		p.requireOnlyActivePostcondition("short replacement", out)
		mustSay(p.t, "short replacement", out, "Warning: The cluster is still being created")
	} else {
		p.checkFailedApply("short-replace", out, code, 0)
	}
	replacement := p.wait("active")
	p.requireNewCreate(failed.UID, replacement)
	p.checkHeldUID(replacement.UID, true)
	p.finishTimedReplacement(replacement.UID, "active")
}

func pipelineSkewedPlatformClock(t *testing.T, shift time.Duration) {
	id := "clock-ahead"
	if shift < 0 {
		id = "clock-behind"
	}
	p := newPipelineRunWithMirror(t, id, false, &pipelineReleaseMirror)
	defer p.verifyBackend()
	p.addEnv("TF_VAR_create_timeout", "10m")
	p.recorder.failFirstCreate(p.name)
	config, vars := p.failedInputs()
	_, plan := p.plan("skew-initial", 0)
	p.requireActions("skewed create", plan, "create")
	p.failedKeyedChange(plan)
	clock := &pipelineFailureClock{path: p.path, shift: shift}
	var fixture pipelineInitialFailure
	p.recorder.setResponseEdit(func(resp *http.Response) error {
		if err := clock.edit(resp); err != nil {
			return err
		}
		return fixture.edit(p.path, resp)
	})
	defer p.recorder.setResponseEdit(nil)
	out := p.applyExpect("skew-initial", 1)
	done := time.Now()
	first, _ := clock.samples(p.recorder)
	p.requireFailedCreateWarning("skewed create", out)
	if first.date.Sub(first.upstreamDate) != shift || first.completed.Sub(first.upstreamCompleted) != shift {
		t.Fatalf("the platform fixture didn't shift both Date and completion by %+ds", int(shift.Seconds()))
	}
	failedFor := done.Sub(first.seen)
	p.logFailureClock("skewed create", first, failedFor)
	if failedFor < 115*time.Second {
		t.Fatalf("platform clock %+ds: CLI recorded failure after %.3fs of the 120s window (want at least 115s)", int(shift.Seconds()), failedFor.Seconds())
	}
	failed := p.originalTimedFailure(&fixture)
	p.checkRecordedFailure(failed)
	p.requireFailedInputs(config, vars)
	p.planFailedReplacement("skew-replace", failed)
	p.requireCreates(1)
	if p.recorder.failedCreates() != 1 {
		t.Fatal("the skewed create rewrite didn't affect exactly one POST")
	}
}

// Samples capture fields sent to the CLI. The first sample's monotonic time
// lets the test measure elapsed time without depending on the runner's Date.
type pipelineFailureSample struct {
	seen                            time.Time
	date, completed                 time.Time
	upstreamDate, upstreamCompleted time.Time
}

func (s pipelineFailureSample) ageAt(now time.Time) time.Duration {
	return s.date.Sub(s.completed) + now.Sub(s.seen)
}

type pipelineFailureClock struct {
	path        string
	shift       time.Duration
	first, last pipelineFailureSample
}

func (c *pipelineFailureClock) edit(resp *http.Response) error {
	rawDate := resp.Header.Get("Date")
	date, dateErr := http.ParseTime(rawDate)
	if rawDate != "" && dateErr == nil && c.shift != 0 {
		resp.Header.Set("Date", date.Add(c.shift).Format(http.TimeFormat))
	}
	if !pipelineResponseIs(resp, http.MethodGet, c.path, http.StatusOK) {
		return nil
	}
	defer resp.Body.Close()
	var row map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&row); err != nil {
		return err
	}
	if row["state"] == "failed" {
		if err := c.observeFailure(row, date, dateErr); err != nil {
			return err
		}
	}
	return rewriteResponse(resp, resp.StatusCode, row)
}

func (c *pipelineFailureClock) observeFailure(row map[string]any, date time.Time, dateErr error) error {
	op := pipelineOperation(row)
	raw := pipelineString(op["completedAt"])
	completed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || dateErr != nil {
		return fmt.Errorf("failed cluster needs both platform Date and operation completion: Date %v, completion %v", dateErr, err)
	}
	c.last = pipelineFailureSample{seen: time.Now(), upstreamDate: date, upstreamCompleted: completed,
		date: date.Add(c.shift), completed: completed.Add(c.shift)}
	if c.first.seen.IsZero() {
		c.first = c.last
	}
	if c.shift != 0 {
		op["completedAt"] = c.last.completed.Format(time.RFC3339Nano)
	}
	return nil
}

func (c *pipelineFailureClock) samples(r *pipelineRecorder) (first, last pipelineFailureSample) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return c.first, c.last
}

func (p *pipelineRun) logFailureClock(step string, sample pipelineFailureSample, elapsed time.Duration) {
	p.t.Helper()
	if sample.seen.IsZero() {
		p.t.Fatalf("%s had no failed response with Date and completion", step)
	}
	p.t.Logf("%s: elapsed %.3fs, upstream Date %s completion %s, delivered Date %s completion %s",
		step, elapsed.Seconds(), sample.upstreamDate.Format(time.RFC3339Nano), sample.upstreamCompleted.Format(time.RFC3339Nano),
		sample.date.Format(time.RFC3339Nano), sample.completed.Format(time.RFC3339Nano))
}
