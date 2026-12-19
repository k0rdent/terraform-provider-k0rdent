package provider

import (
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestClusterSuccessAtPreflightPreventsAFalseFailureWarning(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"succeeded", "running"} {
		t.Run(status, func(t *testing.T) {
			got, p := runPreflightReversal(t, status)
			checkPreflightReads(t, p, got)
			checkPreflightVerdict(t, got, status)
		})
	}
}

func runPreflightReversal(t *testing.T, status string) (keptResult, *keptPlatform) {
	t.Helper()
	// Only preflight sees active. The unfinished create marker forces a poll.
	preflight := func(body map[string]any) {
		op := map[string]any{"executionId": pendingExecution, "status": status}
		if status == "succeeded" {
			op["completedAt"] = pendingCompleted.Format(time.RFC3339)
		}
		body["state"], body["operation"] = settledState, op
	}
	withToken := func(edit func(map[string]any)) func(map[string]any) {
		return func(body map[string]any) {
			edit(body)
			body["tags"] = map[string]any{createTokenTag(): "tok-a"}
		}
	}
	p := &keptPlatform{reads: []func(map[string]any){
		withToken(creatingUnderItsCreate), withToken(preflight), withToken(failedUnderItsCreate),
	}}
	got := keptRun{
		state:  creatingState,
		record: createRecord{UID: identityHeld, Execution: pendingExecution, TokenSent: true, TagDigest: tokenDigest("tok-a")},
		base:   map[string]tftypes.Value{createTokenAttribute: str("tok-a")},
		legacy: map[string][]byte{r3UnsettledKey: []byte("true")},
	}.run(t, p)

	return got, p
}

func checkPreflightReads(t *testing.T, p *keptPlatform, got keptResult) {
	t.Helper()
	if !r3Marker(t, got.plan.private) {
		t.Fatal("the plan lost the unfinished create marker")
	}
	if writes := p.sent(); len(writes) != 0 {
		t.Errorf("recovery sent %v, want no writes", writes)
	}
	p.mu.Lock()
	reads := p.gets
	p.mu.Unlock()
	if reads < 3 {
		t.Fatalf("got %d cluster reads, expected refresh, preflight and a failed poll", reads)
	}
}

func checkPreflightVerdict(t *testing.T, got keptResult, status string) {
	t.Helper()
	text := protoDiagText(got.applied.diags)
	errs := diagnosticErrors(got.applied.diags)
	warned := strings.Contains(text, failedCreateSummary)
	claimed := strings.Contains(text, "with its UID and failed create operation")
	if status == "running" {
		if len(errs) != 0 || !warned || !claimed {
			t.Errorf("expected a warning that apply recorded the failed create, got %s", text)
		}
		if got.record.Execution != pendingExecution || !got.record.CompletedAt.Equal(pendingCompleted) {
			t.Errorf("expected the original failure evidence, got %+v", got.record)
		}
		return
	}
	if len(errs) != 1 || warned || claimed {
		t.Errorf("expected one recovery error without a failed create warning, got %s", text)
	}
	if got.record.Execution != "" || !got.record.CompletedAt.IsZero() {
		t.Errorf("apply retained failure evidence after success in %+v", got.record)
	}
}
