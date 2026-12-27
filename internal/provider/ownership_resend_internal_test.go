package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// The platform can refuse a write for now, and the provider sends it again. By
// then somebody else's object can have the name, so each resend needs a new
// look at the UID.

// refuseFirst answers the provider's first write with status, without doing
// it, and then calls next.
func (w *ownedWorld) refuseFirst(status int, next func()) {
	w.t.Helper()
	var refused atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || strings.HasSuffix(r.URL.Path, "/auth/token") || refused.Swap(true) {
			w.p.serve(rw, r)
			return
		}
		next()
		rw.Header().Set("Retry-After", "0")
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		writeFlipBusy(w.t, rw, status)
	}))
	w.t.Cleanup(server.Close)
	w.p.url = server.URL
}

// refused applies the planned write, whose first request the platform refuses.
func (c heldWrite) refused(t *testing.T, status int, next func(w *ownedWorld)) (*ownedWorld, applied) {
	t.Helper()
	w, prior, planned := c.planned(t)
	w.refuseFirst(status, func() { next(w) })
	w.p.forget()
	return w, w.core().start().apply(t.Context(), prior, planned)
}

func TestAResendGoesOnlyToTheObjectOfTheRow(t *testing.T) {
	t.Parallel()
	for _, c := range heldWrites() {
		if c.writes == "" {
			continue // There is nothing to send again.
		}
		for _, status := range []int{http.StatusConflict, http.StatusTooManyRequests} {
			t.Run(fmt.Sprintf("%s/%s/%d", c.kind, c.name, status), func(t *testing.T) {
				t.Parallel()
				if status == http.StatusTooManyRequests {
					// This one is always sent again, so the swap below comes in time.
					w, done := c.refused(t, status, func(*ownedWorld) {})
					if errs := diagnosticErrors(done.diags); len(errs) > 0 || w.sent() != c.writes {
						t.Fatalf("without a swap it sent %q after the refusal, want %q: %q", w.sent(), c.writes, errs)
					}
				}
				for shown, swap := range swaps() {
					w, done := c.refused(t, status, func(w *ownedWorld) { w.p.showAs(w.uid, swap) })
					if got := w.sent(); got != "" {
						t.Errorf("%s: sent %q to an object that isn't the row's", shown, got)
					}
					if done.state.IsNull() {
						continue
					}
					if w.boundTo(&coreRow{value: done.state}) == foreignUID {
						t.Errorf("%s: the row is bound to the other object now", shown)
					}
				}
			})
		}
	}
}
