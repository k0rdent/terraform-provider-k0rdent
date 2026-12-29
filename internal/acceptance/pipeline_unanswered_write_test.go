package acceptance

import (
	"net/http"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// unansweredWrite is a write whose first request never reached the platform.
// answer is what the provider got instead, zero for a dropped connection, and
// resent is the platform's answer to the second request.
type unansweredWrite struct {
	name, method   string
	answer, resent int
}

var (
	unansweredRename    = unansweredWrite{"patch-503", http.MethodPatch, http.StatusServiceUnavailable, http.StatusOK}
	unansweredDelete    = unansweredWrite{"delete-504", http.MethodDelete, http.StatusGatewayTimeout, http.StatusNoContent}
	unansweredDropped   = unansweredWrite{"delete-drop", http.MethodDelete, 0, http.StatusNoContent}
	allUnansweredWrites = []unansweredWrite{unansweredDelete, unansweredDropped, unansweredRename}
)

func TestAccPipeline_UnansweredWrite(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	if !realAPI {
		t.Parallel()
	}
	for _, write := range allUnansweredWrites {
		t.Run(write.name, func(t *testing.T) {
			if !realAPI {
				t.Parallel()
			}
			p := newPipelineRun(t, write.name)
			defer p.verifyBackend()
			workers := 2
			if realAPI {
				// These assertions need no workers. Each worker would require another server.
				workers = 0
				p.pinPipelineWorkerCounts(workers, workers)
			}
			uid := p.createInterruptedWriteFixture(workers)
			p.exerciseUnansweredWrite(uid, write)
			p.requireCreates(1)
		})
	}
}

func (p *pipelineRun) exerciseUnansweredWrite(uid string, write unansweredWrite) {
	p.t.Helper()
	if write.method == http.MethodDelete {
		p.adopt()
		p.checkDisplay(uid, p.name)
		p.withUnansweredWrite(write, func() { p.destroy(uid) })
		return
	}
	p.renameUnanswered(uid, p.name+"-renamed", write)
	p.adopt()
	p.checkState(uid, "active")
	p.destroy(uid)
}

func (p *pipelineRun) renameUnanswered(uid, display string, write unansweredWrite) {
	p.t.Helper()
	p.addEnv("TF_VAR_display_name", display)
	_, plan := p.plan("rename", 0)
	p.requireActions("rename", plan, "update")
	p.withUnansweredWrite(write, func() { p.apply("rename") })
	p.checkDisplay(uid, display)
}

func (p *pipelineRun) withUnansweredWrite(write unansweredWrite, apply func()) {
	p.t.Helper()
	p.withUnansweredWrites([]unansweredWrite{write}, apply)
}

// withUnansweredWrites loses the answer of each write in turn. They have the
// same method, and the platform sees only the request after the last of them.
func (p *pipelineRun) withUnansweredWrites(writes []unansweredWrite, apply func()) {
	p.t.Helper()
	start := p.recorder.mark()
	last := writes[len(writes)-1]
	var answers []int
	var want []pipelineRequest
	for _, write := range writes {
		answers = append(answers, write.answer)
		want = append(want, pipelineRequest{method: last.method, path: p.path, status: write.answer, fixture: true})
	}
	want = append(want, pipelineRequest{method: last.method, path: p.path, status: last.resent})
	defer p.recorder.interceptWrite(p.t, last.method, p.path, answers...)()
	// Keep the ordered evidence even if the saved apply fails before convergence.
	defer p.requireWrites(start, "unanswered write sequence", want...)
	apply()
}

// Each unanswered write has a check on hardware, on the shared cluster.
func TestUnansweredWritesAllRunOnHardware(t *testing.T) {
	t.Parallel()
	for _, write := range allUnansweredWrites {
		name := testmatrix.PipelineTestPrefix + "UnansweredWrite/" + write.name
		if len(testmatrix.MergedCases[name]) == 0 {
			t.Errorf("no check on hardware stands for %s", name)
		}
	}
}
