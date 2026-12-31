package provider

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestEveryResumedCreateRetriesOneServerError(t *testing.T) {
	for kind := range resumableKinds {
		t.Run(kind, func(t *testing.T) {
			platform, run := resumableRunWithTimeouts(t, kind, nil)
			first := interruptedCreate(run, platform)
			if first.state.IsNull() || !keptInterrupt(first.diags) {
				t.Fatalf("the interrupted create did not keep its row: %v", diagnosticErrors(first.diags))
			}
			refreshed, proof := run.read(first.state, first.private)
			resume := run.plan(refreshed, proof)
			if len(resume.replace) != 0 || resume.state.Equal(refreshed) {
				t.Fatalf("the plan did not resume the original row: %v", resume.replace)
			}

			// The cluster preflight reads once before entering the poll.
			var reads atomic.Int32
			errorAt := int32(1)
			if kind == "cluster" {
				errorAt++
			} else {
				platform.refuseRead(http.StatusInternalServerError)
			}
			platform.setAnswer(func(req *http.Request, _ map[string]any) {
				if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/"+platform.id) {
					return
				}
				switch reads.Add(1) {
				case errorAt - 1:
					platform.refuseRead(http.StatusInternalServerError)
				case errorAt:
					platform.refuseRead(0)
					platform.settle()
				}
			})

			second := run.apply(t.Context(), refreshed, resume)
			if errs := diagnosticErrors(second.diags); len(errs) > 0 {
				t.Fatalf("the resumed apply stopped after %d reads: %v", reads.Load(), errs)
			}
			conforms(t, resume.state, second.state)
			if got := stateOf(t, second.state); got != "active" || reads.Load() <= errorAt {
				t.Errorf("state after %d reads = %q, want active after retrying the poll", reads.Load(), got)
			}
			if n := platform.sent(http.MethodPost, ""); n != 1 {
				t.Errorf("%d creates sent, want one", n)
			}
		})
	}
}
