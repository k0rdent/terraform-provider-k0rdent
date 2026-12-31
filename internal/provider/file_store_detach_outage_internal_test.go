package provider

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// detachOutage is a file store with a consumer, on a platform that fails from the
// first PATCH on for as long as lasts.
type detachOutage struct {
	t     *testing.T
	lasts time.Duration
	// lands says that the first PATCH takes effect although its answer is lost.
	// The platform works on it for five minutes and refuses another one until then.
	lands bool
	// swapped says that another store has the name once the outage is over.
	swapped bool

	began    time.Time
	detached bool
	deleted  bool
	patches  int
	deletes  int
}

func (d *detachOutage) RoundTrip(req *http.Request) (*http.Response, error) {
	reply := httptest.NewRecorder()
	withProjectHostingRegion(http.HandlerFunc(d.serve)).ServeHTTP(reply, req)
	return reply.Result(), nil
}

func (d *detachOutage) serve(w http.ResponseWriter, r *http.Request) {
	patch := r.Method == http.MethodPatch
	if patch {
		d.patches++
		if d.began.IsZero() {
			d.began, d.detached = time.Now(), d.lands
		}
	}
	uid := identityHeld
	if d.swapped && !d.began.IsZero() {
		uid = identityOther
	}
	switch {
	case !d.began.IsZero() && time.Since(d.began) < d.lasts:
		w.WriteHeader(http.StatusBadGateway)
		return
	case r.Method == http.MethodDelete:
		d.deletes++
		d.deleted = true
		w.WriteHeader(http.StatusNoContent)
		return
	case d.deleted:
		writeTestError(d.t, w, http.StatusNotFound, "fixture: gone")
		return
	case patch:
		d.detached = true
	}
	consumers := []any{map[string]any{"ref": "10.0.0.31"}}
	if d.detached {
		consumers = nil
	}
	writeTestJSON(d.t, w, http.StatusOK, map[string]any{
		"id": "x1", "uid": uid, "state": "active", "capacityGiB": 512, "consumers": consumers,
		"reconciling": d.lands && !d.began.IsZero() && time.Since(d.began) < 5*time.Minute,
	})
}

func (d *detachOutage) destroy(t *testing.T, wait waitConfig) diag.Diagnostics {
	t.Helper()
	d.t = t
	client, err := k0rdent.New("https://example.test", k0rdent.WithTransport(newRateLimitTransport(d)))
	if err != nil {
		t.Fatal(err)
	}
	res := outageFileStore(&Meta{Client: client, Endpoint: "https://example.test", Region: "test", Project: "test", Wait: wait})
	raw, s := testValue(t, res, map[string]tftypes.Value{"id": str("x1"), "consumers": consumersValue(t, res, "10.0.0.31")})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	res.Delete(t.Context(), heldDelete(t, st, identityHeld), &resp)
	return resp.Diagnostics
}

// The detach before a file store's delete outlasts an outage as the delete does.
func TestAFileStoreDetachOutlastsAnOutage(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		platform detachOutage
		spent    bool
		fails    bool
		// patches is the most that may go out, and deletes the exact number. Another
		// store is left alone, and the row goes away with a warning.
		patches, deletes int
	}{
		"one lost answer":             {platform: detachOutage{lasts: time.Millisecond}, patches: 2, deletes: 1},
		"eight minutes":               {platform: detachOutage{lasts: 8 * time.Minute}, patches: 2, deletes: 1},
		"the lost patch landed":       {platform: detachOutage{lasts: 3 * time.Minute, lands: true}, patches: 1, deletes: 1},
		"another store has the name":  {platform: detachOutage{lasts: 3 * time.Minute, swapped: true}, patches: 1},
		"it doesn't end":              {platform: detachOutage{lasts: 24 * time.Hour}, fails: true, patches: 1},
		"short, after a full outage":  {platform: detachOutage{lasts: 5 * time.Second}, spent: true, patches: 2, deletes: 1},
		"no end, after a full outage": {platform: detachOutage{lasts: 24 * time.Hour}, spent: true, fails: true, patches: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				p, wait, started := c.platform, outageRun(time.Hour), time.Now()
				if c.spent {
					wait.Outages.add()
				}
				diags := p.destroy(t, wait)
				if diags.HasError() != c.fails || p.patches > c.patches || p.deletes != c.deletes {
					t.Errorf("failed %t after %d patches and %d deletes: %s", diags.HasError(), p.patches, p.deletes, diagText(diags))
				}
				limit := longestOutage + 2*time.Minute
				if c.spent {
					limit = 3 * time.Minute
				}
				if took := time.Since(started); took > limit {
					t.Errorf("the destroy took %s, want at most %s", took, limit)
				}
			})
		})
	}
}
