package provider

import (
	"bytes"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	scopedReceiptNetwork = "network"
	scopedReceiptToken   = "token"
)

type scopedReceiptLossTime int

const (
	scopedReceiptIntact scopedReceiptLossTime = iota
	scopedReceiptBeforeDestroy
	scopedReceiptBeforeRefresh
	scopedReceiptAfterRefresh
	scopedReceiptOnDeferral
)

type scopedReceiptCase struct {
	name       string
	loss       scopedReceiptLossTime
	deferFirst bool
}

type scopedReceiptFixture struct {
	platform               *slowPlatform
	run                    *protocolRun
	route                  string
	deferred, observedLoss atomic.Bool
}

// A missing receipt doesn't prove that a replacement adopted the object.
// Keep the UID and create token fixed throughout each destroy and retry.
func TestScopedReceiptLoss(t *testing.T) {
	cases := []scopedReceiptCase{
		{name: "unchanged"},
		{name: "without_refresh", loss: scopedReceiptBeforeDestroy},
		{name: "refresh_sees_loss", loss: scopedReceiptBeforeRefresh},
		{name: "lost_after_refresh", loss: scopedReceiptAfterRefresh},
		{name: "unchanged_after_429", deferFirst: true},
		{name: "lost_after_429", deferFirst: true, loss: scopedReceiptOnDeferral},
	}
	for _, kind := range []string{scopedReceiptNetwork, "security group"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newScopedReceiptFixture(t, kind, tc)
				made, original := f.create(t)
				state, private := f.prepareDestroy(t, made, tc.loss)
				f.destroy(t, tc, state, private, original)
			})
		}
	}
}

func newScopedReceiptFixture(t *testing.T, kind string, tc scopedReceiptCase) *scopedReceiptFixture {
	t.Helper()
	k := pendingKinds()[kind]
	cfg := k.plan(t, k.build(&Meta{}))
	cfg[createTokenAttribute] = str(scopedReceiptToken)
	p := &slowPlatform{t: t, body: k.body, createState: "active"}
	if err := cfg[k.idAttr].As(&p.id); err != nil {
		t.Fatal(err)
	}
	p.body["uid"] = identityHeld
	collection := "security-groups"
	if kind == scopedReceiptNetwork {
		collection = "networks"
		p.body["dhcpEnabled"], p.body["vlan"] = false, map[string]any{"id": "100"}
	}
	route := "/v1/regions/test/projects/elsewhere/networking/" + collection + "/" + p.id

	f := &scopedReceiptFixture{platform: p, route: route}
	p.setAnswer(f.observe)
	server := httptest.NewServer(f.handler(t, tc))
	t.Cleanup(server.Close)
	f.run = newProtocolRun(t, server.URL, resumableKinds[kind], cfg, map[string]string{"create": "5s", "delete": "5s"})
	return f
}

func (f *scopedReceiptFixture) observe(req *http.Request, body map[string]any) {
	if req.Method == http.MethodDelete {
		f.platform.reap()
	}
	if req.Method != http.MethodGet || req.URL.Path != f.route || body["state"] == "" {
		return
	}
	tags, ok := body["tags"].(map[string]any)
	if !ok || body["uid"] != identityHeld || tags[createTokenTag()] != scopedReceiptToken {
		f.platform.t.Error("fixture changed UID or create token")
	}
	if _, ok := tags[derivedOwnershipTag]; !ok {
		f.observedLoss.Store(true)
	}
}

func (f *scopedReceiptFixture) handler(t *testing.T, tc scopedReceiptCase) http.Handler {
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
		if tc.loss == scopedReceiptOnDeferral {
			dropScopedReceipt(t, f.platform)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		writeFlipBusy(t, w, http.StatusTooManyRequests)
	})
}

func (f *scopedReceiptFixture) create(t *testing.T) (applied, map[string]any) {
	t.Helper()
	r, p := f.run, f.platform
	null := tftypes.NewValue(r.obj, nil)
	made := r.apply(t.Context(), null, r.plan(null, nil))
	if made.state.IsNull() || len(diagnosticErrors(made.diags)) != 0 {
		t.Fatalf("create: %s", protoDiagText(made.diags))
	}
	p.mu.Lock()
	tags, ok := p.body["tags"].(map[string]any)
	original := maps.Clone(tags)
	p.mu.Unlock()
	var keys map[string][]byte
	var held string
	if err := json.Unmarshal(made.private, &keys); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(keys["derived_ownership_receipt"], &held); err != nil {
		t.Fatal(err)
	}
	if !ok || held == "" || held != original[derivedOwnershipTag] || protocolPrivateUID(t, made.private) != identityHeld {
		t.Fatal("create must record the platform's nonempty receipt and UID")
	}

	return made, original
}

func (f *scopedReceiptFixture) prepareDestroy(t *testing.T, made applied, loss scopedReceiptLossTime) (tftypes.Value, []byte) {
	t.Helper()
	r, p := f.run, f.platform
	state, private := made.state, made.private
	f.observedLoss.Store(false)
	switch loss {
	case scopedReceiptAfterRefresh:
		state, private = r.read(state, private)
		if state.IsNull() || !bytes.Equal(private, made.private) {
			t.Fatal("clean refresh lost ownership proof")
		}
		dropScopedReceipt(t, p)
	case scopedReceiptBeforeDestroy:
		dropScopedReceipt(t, p)
	case scopedReceiptBeforeRefresh:
		dropScopedReceipt(t, p)
		state, private = r.read(state, private)
		if !f.observedLoss.Load() || !state.Equal(made.state) || !bytes.Equal(private, made.private) {
			t.Fatal("refresh must see the missing receipt and retain the original state and proof")
		}
	}

	return state, private
}

func (f *scopedReceiptFixture) destroy(t *testing.T, tc scopedReceiptCase, state tftypes.Value, private []byte, original map[string]any) {
	t.Helper()
	f.observedLoss.Store(false)
	got := f.run.destroy(state, private)
	if f.deferred.Load() != tc.deferFirst {
		t.Fatal("expected the configured number of deferred DELETEs")
	}
	if tc.loss != scopedReceiptIntact {
		f.checkRefusal(t, state, private, got)
		f.platform.setField("tags", original)
		got = f.run.destroy(got.state, got.private)
	}
	checkScopedReceiptWrites(t, f.platform, f.route, 1)
	if len(diagnosticErrors(got.diags)) != 0 || !got.state.IsNull() || len(got.private) != 0 {
		t.Fatalf("destroy with matching receipt must clear state and proof: %s", protoDiagText(got.diags))
	}
}

func (f *scopedReceiptFixture) checkRefusal(t *testing.T, state tftypes.Value, private []byte, got applied) {
	t.Helper()
	checkScopedReceiptWrites(t, f.platform, f.route, 0)
	errs := strings.Join(diagnosticErrors(got.diags), " ")
	if !f.observedLoss.Load() || !strings.Contains(strings.ToLower(errs), "receipt") {
		t.Fatalf("destroy must observe receipt loss and report a receipt error: %s", protoDiagText(got.diags))
	}
	if !got.state.Equal(state) || !bytes.Equal(got.private, private) {
		t.Fatal("refused destroy must retain the original state and private proof")
	}
}

func dropScopedReceipt(t *testing.T, p *slowPlatform) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tags, ok := p.body["tags"].(map[string]any)
	if !ok || tags[derivedOwnershipTag] == nil {
		t.Error("the object has no receipt to remove")
		return
	}
	remaining := maps.Clone(tags)
	delete(remaining, derivedOwnershipTag)
	p.body["tags"] = remaining
}

// Count writes reaching the platform separately from the gateway's 429.
func checkScopedReceiptWrites(t *testing.T, p *slowPlatform, route string, wantDeletes int) {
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
