package provider

import (
	"strings"
	"testing"
)

func TestWebhookTakeoverRefusesSubscriptionTurnedOffDuringRotation(t *testing.T) {
	t.Parallel()
	w := adoptableWebhook(t)
	disableWebhookAfterTakeoverRotation(w)

	done := w.apply()
	if got := w.sent(); got != "rotate" {
		t.Fatalf("sent %q, want one rotation", got)
	}
	w.keeps(w.uid)
	if done.row != nil {
		row := done.row
		p := w.core().start()
		var next coreRun
		refreshed := w.core().refresh(p, row, &next)
		planned, _ := w.core().plan(p, refreshed, &next)
		t.Fatalf("takeover saved subscription %s while off, and the next plan is %q: %q",
			w.boundTo(row), planned.action, next.planWarns)
	}
	if len(done.planErrs) != 0 {
		t.Fatalf("the plan was refused: %q", done.planErrs)
	}
	containsAll(t, "the refusal", strings.Join(done.applyErrs, "\n"), w.uid,
		"turned off during takeover", "remove `adopt_uid`", "terraform apply")

	w.set(map[string]any{adoptUIDAttribute: nil})
	w.p.forget()
	w.applies()
	if w.row == nil || w.row.tainted {
		t.Fatalf("recovery failed to save a usable row: %+v", w.row)
	}
	if got, id := w.sent(), w.boundTo(w.row); got != "create" || id == "" || id == w.uid {
		t.Fatalf("recovery sent %q and saved %q, want a new subscription", got, id)
	}
}
