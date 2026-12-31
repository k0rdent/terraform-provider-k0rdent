package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// settledRefusal is an object that reads `active` throughout, whose first
// refusals DELETEs get the 409 in body. The next one is taken.
type settledRefusal struct {
	t          *testing.T
	body       string
	retryAfter string
	refusals   int
	stallAfter int                                          // a read stalls once this many DELETEs were refused
	second     func(w http.ResponseWriter, r *http.Request) // answers every DELETE after the first

	mu      sync.Mutex
	deletes int
	last    time.Time
	gaps    []time.Duration
	gone    bool
}

func (a *settledRefusal) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a.stalls(r) {
		<-r.Context().Done()
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case a.gone:
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		a.write(w, `{"error":{"code":404,"message":"not found"}}`)
	case r.Method != http.MethodDelete:
		writeJSON(w, map[string]any{"id": "x1", "uid": identityHeld, "state": "active"})
	default:
		if a.deletes++; a.deletes > 1 {
			a.gaps = append(a.gaps, time.Since(a.last))
		}
		a.last = time.Now()
		if a.second != nil && a.deletes > 1 {
			a.second(w, r)
			return
		}
		if a.deletes > a.refusals {
			a.gone = true
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if a.retryAfter != "" {
			w.Header().Set("Retry-After", a.retryAfter)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		a.write(w, a.body)
	}
}

func (a *settledRefusal) stalls(r *http.Request) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return r.Method == http.MethodGet && a.stallAfter > 0 && a.deletes >= a.stallAfter
}

func (a *settledRefusal) write(w http.ResponseWriter, body string) {
	if _, err := io.WriteString(w, body); err != nil {
		a.t.Errorf("answering: %v", err)
	}
}

func (a *settledRefusal) destroy(t *testing.T, r func(*Meta) resource.Resource, timeout time.Duration) diag.Diagnostics {
	t.Helper()
	a.t = t
	server := httptest.NewServer(withProjectHostingRegion(a))
	t.Cleanup(server.Close)
	meta := resendingMeta(t, server.URL)
	meta.Wait.Timeout, meta.Wait.Interval = timeout, time.Millisecond
	res := r(meta)
	raw, s := testValue(t, res, map[string]tftypes.Value{"id": str("x1")})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	res.Delete(context.Background(), heldDelete(t, st, identityHeld), &resp)
	// A request that the destroy gave up on can still be in the handler.
	a.mu.Lock()
	defer a.mu.Unlock()
	return resp.Diagnostics
}

var settledRefusalKinds = map[string]struct {
	build func(*Meta) resource.Resource
	asks  int
}{
	"cluster":        {func(m *Meta) resource.Resource { return withMeta(&clusterResource{}, m) }, maxDeleteAsks},
	"instance group": {func(m *Meta) resource.Resource { return withMeta(&instanceGroupResource{}, m) }, 1},
}

// API v1.3 refuses the delete of an active cluster or instance group with a
// Retry-After while its credentials change. Later versions also refuse it with
// CONFLICT_STATE while a security group of its VPC is being created.
func TestADestroyWaitsOutARefusalThatClears(t *testing.T) {
	t.Parallel()
	for kind, k := range settledRefusalKinds {
		for name, api := range map[string]*settledRefusal{
			"CONFLICT_STATE":           {body: conflictV14(conflictState), refusals: 6},
			"credentials, Retry-After": {body: conflictV14(conflictInUse), retryAfter: "1", refusals: 1},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				t.Parallel()
				if diags := api.destroy(t, k.build, time.Minute); diags.HasError() {
					t.Fatalf("destroy failed: %s", diagText(diags))
				}
				if api.deletes != api.refusals+1 || !api.gone {
					t.Errorf("%d DELETEs, gone %t, want %d refused and one taken", api.deletes, api.gone, api.refusals)
				}
				if api.retryAfter != "" && api.gaps[0] < time.Second {
					t.Errorf("sent again after %s, before the Retry-After ended", api.gaps[0])
				}
			})
		}
	}
}

// A refusal that nothing says will end isn't waited for.
func TestADestroyReportsARefusalThatMayNotClear(t *testing.T) {
	t.Parallel()
	for kind, k := range settledRefusalKinds {
		for name, api := range map[string]*settledRefusal{
			"in use":       {body: conflictV14(conflictInUse), refusals: 1 << 30},
			"wrong region": {body: topLevelOnly("PROJECT_REGION_MISMATCH"), refusals: 1 << 30},
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				t.Parallel()
				started := time.Now()
				diags := api.destroy(t, k.build, time.Minute)
				if !diags.HasError() || !strings.Contains(diagText(diags), "Could not delete the "+kind) {
					t.Fatalf("want the platform's refusal, got: %s", diagText(diags))
				}
				if api.deletes != k.asks || time.Since(started) > 30*time.Second {
					t.Errorf("%d DELETEs in %s, want %d at once", api.deletes, time.Since(started), k.asks)
				}
			})
		}
	}
}

func TestADestroyStillRefusedAtItsTimeoutReportsTheRefusal(t *testing.T) {
	t.Parallel()
	for kind, k := range settledRefusalKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			api := &settledRefusal{body: conflictV14(conflictState), refusals: 1 << 30}
			text := diagText(api.destroy(t, k.build, 2*time.Second))
			for _, want := range []string{"Could not delete the " + kind, conflictState, "req-1"} {
				if !strings.Contains(text, want) {
					t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
				}
			}
			if api.deletes <= k.asks {
				t.Errorf("%d DELETEs, want it to keep asking until the timeout", api.deletes)
			}
		})
	}
}

// The time can also run out in a read between two deletes.
func TestADestroyThatRunsOutOfTimeInAReadReportsTheRefusal(t *testing.T) {
	t.Parallel()
	for kind, k := range settledRefusalKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			api := &settledRefusal{body: conflictV14(conflictState), refusals: 1 << 30, stallAfter: 1}
			text := diagText(api.destroy(t, k.build, time.Second))
			for _, want := range []string{"Could not delete the " + kind, conflictState, "req-1"} {
				if !strings.Contains(text, want) {
					t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
				}
			}
		})
	}
}

// What ends the destroy later stays the error. The earlier refusal is context,
// and a delete without an answer may have been taken.
func TestADestroyReportsWhatEndedItAfterARefusal(t *testing.T) {
	t.Parallel()
	const maybe = "the request may already have taken effect"
	answers := func(status int, reason, id string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "1")
			}
			w.WriteHeader(status)
			if _, err := fmt.Fprintf(w, `{"error":{"code":%d,"reason":%q,"message":"later","request_id":%q}}`, status, reason, id); err != nil {
				t.Errorf("answering: %v", err)
			}
		}
	}
	for name, tc := range map[string]struct {
		second  func(http.ResponseWriter, *http.Request)
		first   string
		says    []string
		without string
	}{
		"no answer":   {second: func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, first: "deadline exceeded", says: []string{maybe, conflictState, "req-1"}},
		"a later 429": {second: answers(http.StatusTooManyRequests, "RATE_LIMITED", "req-2"), first: "429", says: []string{conflictState, "req-1"}, without: maybe},
		"a later 403": {second: answers(http.StatusForbidden, "ROLE_MISSING", "req-2"), first: "ROLE_MISSING", without: maybe},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			api := &settledRefusal{body: conflictV14(conflictState), refusals: 1 << 30, second: tc.second}
			diags := api.destroy(t, settledRefusalKinds[nameCluster].build, time.Second)
			text := diagText(diags)
			if len(diags.Errors()) != 1 || diags.Errors()[0].Summary() != summaryClusterNotDeleted || api.deletes != 2 {
				t.Fatalf("want one error after two deletes, sent %d:\n%s", api.deletes, text)
			}
			at := strings.Index(text, tc.first)
			if at < 0 || strings.Contains(text, conflictState) && strings.Index(text, conflictState) < at {
				t.Errorf("the error doesn't start with %q:\n%s", tc.first, text)
			}
			for _, want := range tc.says {
				if !strings.Contains(text, want) {
					t.Errorf("the error doesn't say %q:\n%s", want, text)
				}
			}
			if tc.without != "" && strings.Contains(text, tc.without) {
				t.Errorf("the error says %q:\n%s", tc.without, text)
			}
		})
	}
}
