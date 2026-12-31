package provider

import (
	"context"
	"net/http"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// awaitMintHold waits until a token request may go out. An operation without
// the time for a wait the platform asked for gets that refusal, unsent.
func (t rateLimitTransport) awaitMintHold(ctx context.Context, req *http.Request) error {
	until, refusal := t.hold.get()
	wait := until.Sub(t.now())
	if wait <= 0 {
		return nil
	}
	if left, why := t.waitLimit(ctx); wait >= left {
		if refusal == nil {
			return nil // Only the provider's own backoff is left, and this operation has no later chance.
		}
		k0rdent.ReportDeadlineStop(ctx)
		own := *refusal
		own.wait, own.limit = max(wait.Round(time.Second), time.Second), why
		return &own
	}
	logWait(ctx, whyNoToken+", waiting before asking again", wait, map[string]any{
		nameMethod: req.Method, "path": redactDiagnosticText(req.URL.EscapedPath()), "wait": wait.String(),
	})
	return t.sleep(ctx, wait)
}
