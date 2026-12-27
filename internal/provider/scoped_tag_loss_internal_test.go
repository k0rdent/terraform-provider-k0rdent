package provider

import (
	"bytes"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	tagLossNetwork     = "network"
	scopedTagLossToken = "token"
)

type scopedTagLossTime int

const (
	scopedTagsIntact scopedTagLossTime = iota
	scopedTagsLostBeforeDestroy
	scopedTagsLostBeforeRefresh
	scopedTagsLostAfterRefresh
	scopedTagsLostOnDeferral
)

type scopedTagCase struct {
	name       string
	loss       scopedTagLossTime
	deferFirst bool
}

type scopedTagFixture struct {
	platform               *slowPlatform
	run                    *protocolRun
	route                  string
	deferred, observedLoss atomic.Bool
}

// An object that lost its create token is still the row's object. Its UID stays
// fixed throughout each destroy and retry.
func TestScopedTagLoss(t *testing.T) {
	cases := []scopedTagCase{
		{name: "unchanged"},
		{name: "without_refresh", loss: scopedTagsLostBeforeDestroy},
		{name: "refresh_sees_loss", loss: scopedTagsLostBeforeRefresh},
		{name: "lost_after_refresh", loss: scopedTagsLostAfterRefresh},
		{name: "unchanged_after_429", deferFirst: true},
		{name: "lost_after_429", deferFirst: true, loss: scopedTagsLostOnDeferral},
	}
	for _, kind := range []string{tagLossNetwork, "security group"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newScopedTagFixture(t, kind, tc)
				made := f.create(t)
				state, private := f.prepareDestroy(t, made, tc.loss)
				f.destroy(t, tc, state, private)
			})
		}
	}
}

func newScopedTagFixture(t *testing.T, kind string, tc scopedTagCase) *scopedTagFixture {
	t.Helper()
	k := pendingKinds()[kind]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str(scopedTagLossToken)
	p := &slowPlatform{t: t, body: k.body, createState: "active"}
	if err := cfg[k.idAttr].As(&p.id); err != nil {
		t.Fatal(err)
	}
	p.body["uid"] = identityHeld
	collection := "security-groups"
	if kind == tagLossNetwork {
		collection = "networks"
		p.body["dhcpEnabled"], p.body["vlan"] = false, map[string]any{"id": "100"}
	}
	route := "/v1/regions/test/projects/elsewhere/networking/" + collection + "/" + p.id

	f := &scopedTagFixture{platform: p, route: route}
	p.setAnswer(f.observe)
	server := httptest.NewServer(f.handler(t, tc))
	t.Cleanup(server.Close)
	f.run = newProtocolRun(t, server.URL, resumableKinds[kind], cfg, map[string]string{"create": "5s", "delete": "5s"})
	return f
}

func (f *scopedTagFixture) observe(req *http.Request, body map[string]any) {
	if req.Method == http.MethodDelete {
		f.platform.reap()
	}
	if req.Method != http.MethodGet || req.URL.Path != f.route || body["state"] == "" {
		return
	}
	tags, ok := body["tags"].(map[string]any)
	if !ok || body["uid"] != identityHeld {
		f.platform.t.Error("fixture changed the UID")
	}
	if _, ok := tags[createTokenTag()]; !ok {
		f.observedLoss.Store(true)
	}
}

func (f *scopedTagFixture) handler(t *testing.T, tc scopedTagCase) http.Handler {
	next := f.platform.handler()
	if !tc.deferFirst {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// A 429 leaves the object active. The platform records every subsequent attempt.
		if req.Method != http.MethodDelete || !f.deferred.CompareAndSwap(false, true) {
			next.ServeHTTP(w, req)
			return
		}
		if req.URL.Path != f.route {
			t.Errorf("unexpected DELETE %s", req.URL.Path)
		}
		if tc.loss == scopedTagsLostOnDeferral {
			dropScopedToken(t, f.platform)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		writeFlipBusy(t, w, http.StatusTooManyRequests)
	})
}

func (f *scopedTagFixture) create(t *testing.T) applied {
	t.Helper()
	r, p := f.run, f.platform
	null := tftypes.NewValue(r.obj, nil)
	made := r.apply(t.Context(), null, r.plan(null, nil))
	if made.state.IsNull() || len(diagnosticErrors(made.diags)) != 0 {
		t.Fatalf("create: %s", protoDiagText(made.diags))
	}
	p.mu.Lock()
	tags, ok := p.body["tags"].(map[string]any)
	p.mu.Unlock()
	if !ok || tags[createTokenTag()] != scopedTagLossToken || protocolPrivateUID(t, made.private) != identityHeld {
		t.Fatal("the create must send its token and record the UID")
	}
	return made
}

func (f *scopedTagFixture) prepareDestroy(t *testing.T, made applied, loss scopedTagLossTime) (tftypes.Value, []byte) {
	t.Helper()
	r, p := f.run, f.platform
	state, private := made.state, made.private
	f.observedLoss.Store(false)
	switch loss {
	case scopedTagsLostAfterRefresh:
		state, private = r.read(state, private)
		if state.IsNull() || !bytes.Equal(private, made.private) {
			t.Fatal("a clean refresh changed the row")
		}
		dropScopedToken(t, p)
	case scopedTagsLostBeforeDestroy:
		dropScopedToken(t, p)
	case scopedTagsLostBeforeRefresh:
		dropScopedToken(t, p)
		state, private = r.read(state, private)
		if !f.observedLoss.Load() || !state.Equal(made.state) || !bytes.Equal(private, made.private) {
			t.Fatal("the refresh must see the missing token and leave the row as it is")
		}
	}

	return state, private
}

func (f *scopedTagFixture) destroy(t *testing.T, tc scopedTagCase, state tftypes.Value, private []byte) {
	t.Helper()
	f.observedLoss.Store(false)
	got := f.run.destroy(state, private)
	if f.deferred.Load() != tc.deferFirst {
		t.Fatal("expected the configured number of deferred DELETEs")
	}
	if tc.loss != scopedTagsIntact && !f.observedLoss.Load() {
		t.Fatal("the destroy never read the object without its token")
	}
	checkScopedWrites(t, f.platform, f.route, 1)
	if len(diagnosticErrors(got.diags)) != 0 || !got.state.IsNull() || len(got.private) != 0 {
		t.Fatalf("the destroy must delete the object and clear the row: %s", protoDiagText(got.diags))
	}
}

func dropScopedToken(t *testing.T, p *slowPlatform) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tags, ok := p.body["tags"].(map[string]any)
	if !ok || tags[createTokenTag()] == nil {
		t.Error("the object has no token to remove")
		return
	}
	remaining := maps.Clone(tags)
	delete(remaining, createTokenTag())
	p.body["tags"] = remaining
}

// Count writes reaching the platform separately from the gateway's 429.
func checkScopedWrites(t *testing.T, p *slowPlatform, route string, wantDeletes int) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	creates, deletes := 0, 0
	for _, call := range p.requests {
		switch {
		case strings.HasPrefix(call, "GET "):
		case call == "POST "+strings.TrimSuffix(route, "/"+p.id):
			creates++
		case call == "DELETE "+route:
			deletes++
		default:
			t.Errorf("unexpected mutation %s", call)
		}
	}
	if creates != 1 || deletes != wantDeletes {
		t.Fatalf("creates=%d deletes=%d, want 1 and %d", creates, deletes, wantDeletes)
	}
}
