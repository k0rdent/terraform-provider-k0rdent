package provider

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// gatewayOutage answers each DELETE with status until it ends. The cluster
// stays active, or belongs to somebody else once the first DELETE failed.
type gatewayOutage struct {
	status     int
	retryAfter string
	ends       time.Time
	reused     bool

	mu      sync.Mutex
	deletes []time.Time
	taken   bool
}

func (g *gatewayOutage) serve(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if r.Method != http.MethodDelete && g.taken {
			writeTestError(t, w, http.StatusNotFound, "fixture: gone")
			return
		}
		if r.Method != http.MethodDelete {
			uid := identityHeld
			if g.reused && len(g.deletes) > 0 && time.Since(g.deletes[0]) >= time.Second {
				uid = identityOther
			}
			writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": uid, "state": "active"})
			return
		}
		g.deletes = append(g.deletes, time.Now())
		if time.Now().Before(g.ends) {
			if g.retryAfter != "" {
				w.Header().Set("Retry-After", g.retryAfter)
			}
			writeTestError(t, w, g.status, "fixture: gateway outage")
			return
		}
		g.taken = true
		w.WriteHeader(http.StatusNoContent)
	})
}

func (g *gatewayOutage) destroy(t *testing.T, timeout, stop time.Duration) diag.Diagnostics {
	t.Helper()
	handler := g.serve(t)
	rt := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		return reply.Result(), nil
	}))
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(rt))
	if err != nil {
		t.Fatal(err)
	}
	r := withMeta(&clusterResource{}, &Meta{Client: client, Endpoint: "https://example.test", Region: "test", Project: "test",
		Wait: waitConfig{Timeout: timeout, Interval: DefaultPollInterval}})
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	if stop > 0 {
		time.AfterFunc(stop, cancel)
	}
	var diags diag.Diagnostics
	h := heldTestCluster(r, identityHeld)
	ctx = clusterDeleteContext(ctx, h, heldPin(ctx, nil, h.target, h.id, h.uid), createRecord{}, false)
	(&clusterDelete{r: r, h: h, onBusy: destroyCancels, keep: true, diags: &diags}).destroy(ctx)
	return diags
}

func TestClusterDeleteOutlastsAShortGatewayOutage(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadGateway, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := &gatewayOutage{status: status, ends: time.Now().Add(3*DefaultPollInterval - time.Second)}
				diags := g.destroy(t, time.Hour, 0)
				if diags.HasError() || !g.taken || len(g.deletes) != maxDeleteAsks {
					t.Errorf("sent %d deletes, taken %t: %s", len(g.deletes), g.taken, diagText(diags))
				}
			})
		})
	}
}

func TestClusterDeletePauseBetweenUnansweredAsks(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		outage  *gatewayOutage
		timeout time.Duration
		lasts   time.Duration // the outage, 40 seconds if zero
		stop    time.Duration // an interrupt, if set
		deletes int
		taken   bool
		text    string
	}{
		{"honors Retry-After", &gatewayOutage{retryAfter: "45"}, time.Hour, 0, 0, 2, true, ""},
		{"doesn't wait out a Retry-After beyond the timeout", &gatewayOutage{retryAfter: "7200"}, time.Hour, time.Second, 0, 2, true, ""},
		{"leaves time to send again", &gatewayOutage{retryAfter: "3000"}, time.Hour, time.Second, 0, 2, true, ""},
		{"asks again within a short timeout", &gatewayOutage{}, DefaultPollInterval / 2, time.Second, 0, 2, true, ""},
		{"checks the UID after the pause", &gatewayOutage{reused: true}, time.Hour, 0, 0, 1, false, "is another cluster now"},
		{"stops when interrupted", &gatewayOutage{}, time.Hour, 0, time.Second, 1, false, "may or may not be deleting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				g := tc.outage
				g.status, g.ends = http.StatusGatewayTimeout, time.Now().Add(cmp.Or(tc.lasts, 40*time.Second))
				start := time.Now()
				diags := g.destroy(t, tc.timeout, tc.stop)
				if text := diagText(diags); len(g.deletes) != tc.deletes || g.taken != tc.taken || !strings.Contains(text, tc.text) || (text == "") != (tc.text == "") {
					t.Errorf("sent %d deletes in %s, taken %t: %s", len(g.deletes), time.Since(start), g.taken, text)
				}
			})
		})
	}
}
