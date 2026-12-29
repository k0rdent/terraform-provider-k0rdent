package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/fake"
)

// ownedPlatform serves the fake API for one test case. It records provider
// writes and can modify responses to simulate object states that the fake
// can't produce directly.
type ownedPlatform struct {
	t      *testing.T
	api    *fake.Transport
	bearer string
	url    string

	mu sync.Mutex
	// writes are the provider's writes, as "METHOD path".
	writes []string
	// posted is the last create the provider sent.
	posted struct {
		path string
		body map[string]any
	}
	// patched is the last PATCH the provider sent.
	patched map[string]any
	// interrupt is called once a create was answered, on the next read.
	interrupt func()
	created   bool
	// gate blocks a read of path until the test releases it. openGate clears
	// the block because a request can still reach the server after the
	// provider stops waiting.
	gate func(path string)
	// passing is called twice for each of the provider's requests, before the
	// platform gets it and before the provider gets the answer. The request or
	// the answer goes on when it returns.
	passing func()
	// first runs before the platform receives the provider's next create so a
	// request from an earlier run can arrive first.
	first func(path string, body map[string]any)
	// lose answers the provider's next create in the platform's place, after the
	// platform handled it.
	lose func(w http.ResponseWriter)
	// hide answers a read of path with a 404.
	hide func(path string) bool
	// failing is the status that a read of path fails with, or 0.
	failing func(path string) int
	// conflicts answers a create of the provider with a 409 for the reason it
	// returns. The platform doesn't get that create.
	conflicts func(body map[string]any) string
	// refuse answers every read that names one of these with a 403.
	refuse []string
	// shown modifies read responses for the object identified by UID.
	shown map[string]func(map[string]any)
	// reshaped modifies read responses by path for an object without a UID.
	reshaped map[string]func(map[string]any)
	// unlisted is the ID of an object that no list has yet.
	unlisted string
	// updated edits the answers to the provider's updates.
	updated func(object map[string]any)
	// marker is a display name that triggers a failure or delay in the fake.
	// The test inserts it into create requests and removes it from responses
	// so the configuration doesn't need the marker.
	marker string
	// keepMarkers exposes names that drive the fake when testing their preservation.
	keepMarkers bool
	// afterMutation observes the fake after it accepts a provider write.
	afterMutation func()
}

// markerPrefix starts every display name the fake acts on.
const markerPrefix = "fake-"

func newOwnedPlatform(t *testing.T, api *fake.Transport) *ownedPlatform {
	t.Helper()
	p := &ownedPlatform{t: t, api: api, shown: map[string]func(map[string]any){}}
	id, secret := api.ServiceAccount()
	var minted struct {
		AccessToken string `json:"access_token"`
	}
	status, raw := p.call(http.MethodPost, "/v1/regions/global/auth/token",
		map[string]any{"grant_type": "client_credentials", "client_id": id, "client_secret": secret})
	if err := json.Unmarshal(raw, &minted); err != nil || status != http.StatusOK {
		t.Fatalf("mint for the test's own requests answered %d: %v", status, err)
	}
	p.bearer = minted.AccessToken
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

// call is a request of the test's own, which isn't recorded.
func (p *ownedPlatform) call(method, path string, body any) (int, []byte) {
	p.t.Helper()
	var sent io.Reader = http.NoBody
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		sent = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.api.Endpoint()+path, sent)
	if err != nil {
		p.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if p.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+p.bearer)
	}
	return p.answer(req)
}

func (p *ownedPlatform) answer(req *http.Request) (int, []byte) {
	p.t.Helper()
	resp, err := p.api.RoundTrip(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func (p *ownedPlatform) serve(w http.ResponseWriter, r *http.Request) {
	sent, err := io.ReadAll(r.Body)
	if err != nil {
		p.t.Errorf("read the provider's request: %v", err)
	}
	if p.passing != nil && !strings.HasSuffix(r.URL.Path, "/auth/token") {
		p.passing()
		defer p.passing()
	}
	if gate := p.gateNow(); gate != nil && r.Method == http.MethodGet {
		gate(r.URL.Path)
	}
	if p.interrupted(r) {
		// An answer could still reach the provider before the interrupt does.
		var failed error
		if dropConnection(w, &failed); failed != nil {
			p.t.Errorf("drop the interrupted read: %v", failed)
		}
		return
	}
	p.landFirst(r, sent)
	refused, sent := p.beforeAnswer(r, sent)
	if p.hide != nil && r.Method == http.MethodGet && p.hide(r.URL.Path) {
		writeTestError(p.t, w, http.StatusNotFound, "not found")
		return
	}
	if p.failing != nil && r.Method == http.MethodGet {
		if status := p.failing(r.URL.Path); status != 0 {
			writeTestError(p.t, w, status, http.StatusText(status))
			return
		}
	}
	if refused {
		writeTestError(p.t, w, http.StatusForbidden, "the caller can't read this")
		return
	}
	if p.conflict(w, r, sent) {
		return
	}
	forwarded, err := http.NewRequestWithContext(r.Context(), r.Method, p.api.Endpoint()+r.URL.RequestURI(), bytes.NewReader(sent))
	if err != nil {
		p.t.Errorf("forward the provider's request: %v", err)
		return
	}
	forwarded.Header = r.Header.Clone()
	resp, err := p.api.RoundTrip(forwarded)
	if err != nil {
		return // The provider gave the request up.
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Errorf("read the fake's answer: %v", err)
	}
	if p.afterMutation != nil && r.Method != http.MethodGet &&
		!strings.HasSuffix(r.URL.Path, "/auth/token") && resp.StatusCode/100 == 2 {
		p.afterMutation()
	}
	if lose := p.takeLoss(r); lose != nil {
		lose(w)
		return
	}
	raw = p.show(raw, r.Method == http.MethodGet)
	if edit := p.reshaped[r.URL.Path]; edit != nil && r.Method == http.MethodGet && resp.StatusCode == http.StatusOK {
		raw = editedAnswer(p.t, raw, edit)
	}
	if p.updated != nil && r.Method == http.MethodPatch {
		raw = editedAnswer(p.t, raw, p.updated)
	}
	maps.Copy(w.Header(), resp.Header)
	w.Header().Del("Content-Length")
	// Date has one-second precision. Rounding down can make a failure in the
	// same second appear to have occurred after the recorded time.
	w.Header().Set("Date", time.Now().Add(time.Second).UTC().Format(http.TimeFormat))
	w.WriteHeader(resp.StatusCode)
	if _, err := w.Write(raw); err != nil && r.Context().Err() == nil {
		p.t.Errorf("answer the provider: %v", err)
	}
}

// conflict reports whether it answered the provider's create.
func (p *ownedPlatform) conflict(w http.ResponseWriter, r *http.Request, sent []byte) bool {
	if p.conflicts == nil || !isCreate(r) {
		return false
	}
	var body map[string]any
	if err := json.Unmarshal(sent, &body); err != nil {
		p.t.Errorf("read the provider's create: %v", err)
	}
	reason := p.conflicts(body)
	if reason == "" {
		return false
	}
	writeTestJSON(p.t, w, http.StatusConflict, map[string]any{"error": map[string]any{
		"code": http.StatusConflict, "message": "already exists", "details": []any{map[string]any{"reason": reason}},
	}})
	return true
}

func editedAnswer(t *testing.T, raw []byte, edit func(object map[string]any)) []byte {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Errorf("edit an answer: %v", err)
		return raw
	}
	edit(object)
	out, err := json.Marshal(object)
	if err != nil {
		t.Errorf("edit an answer: %v", err)
	}
	return out
}

// isCreate reports a create of the provider, which isn't a token request.
func isCreate(r *http.Request) bool {
	return r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/auth/token")
}

func (p *ownedPlatform) takeLoss(r *http.Request) func(http.ResponseWriter) {
	if !isCreate(r) {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	lose := p.lose
	p.lose = nil
	return lose
}

// landFirst lets an earlier run's request land before the provider's create.
func (p *ownedPlatform) landFirst(r *http.Request, sent []byte) {
	if !isCreate(r) {
		return
	}
	p.mu.Lock()
	first := p.first
	p.first = nil
	p.mu.Unlock()
	if first == nil {
		return
	}
	var body map[string]any
	if err := json.Unmarshal(sent, &body); err != nil {
		p.t.Errorf("read the provider's create: %v", err)
	}
	first(r.URL.Path, body)
}

// interrupted cancels the run on the first read after its create.
func (p *ownedPlatform) interrupted(r *http.Request) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Method != http.MethodGet || !p.created || p.interrupt == nil || strings.HasSuffix(r.URL.Path, "/auth/token") {
		return false
	}
	p.interrupt()
	p.interrupt = nil
	return true
}

// beforeAnswer records the request. It reports whether to refuse it, and
// returns the body to pass on.
func (p *ownedPlatform) beforeAnswer(r *http.Request, sent []byte) (bool, []byte) {
	if strings.HasSuffix(r.URL.Path, "/auth/token") {
		return false, sent
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Method == http.MethodGet {
		return slices.ContainsFunc(p.refuse, func(name string) bool { return strings.Contains(r.URL.Path, name) }), sent
	}
	p.writes = append(p.writes, r.Method+" "+r.URL.Path)
	if r.Method == http.MethodPost {
		p.created = true
		p.posted.path, p.posted.body = r.URL.Path, nil
		if err := json.Unmarshal(sent, &p.posted.body); err != nil {
			p.t.Errorf("read the provider's create: %v", err)
		}
		sent = p.mark(sent)
	}
	if r.Method == http.MethodPatch {
		// What the provider writes is what the platform shows from here on.
		clear(p.shown)
		p.patched = nil
		if err := json.Unmarshal(sent, &p.patched); err != nil {
			p.t.Errorf("read the provider's update: %v", err)
		}
	}
	return false, sent
}

// mark puts the marker into a create.
func (p *ownedPlatform) mark(sent []byte) []byte {
	if p.marker == "" {
		return sent
	}
	body := maps.Clone(p.posted.body)
	body["displayName"] = p.marker
	out, err := json.Marshal(body)
	if err != nil {
		p.t.Errorf("mark a create: %v", err)
		return sent
	}
	return out
}

// show hides the marker in an answer, and applies the edits to every object
// in a read, alone or in a list.
func (p *ownedPlatform) show(raw []byte, read bool) []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	marked := !p.keepMarkers && bytes.Contains(raw, []byte(`"`+markerPrefix))
	if len(p.shown) == 0 && !marked && p.unlisted == "" {
		return raw
	}
	var body any
	if json.Unmarshal(raw, &body) != nil {
		return raw
	}
	if marked {
		unmark(body)
	}
	if read {
		p.edit(body)
		p.leaveOut(body)
	}
	out, err := json.Marshal(body)
	if err != nil {
		p.t.Errorf("edit an answer: %v", err)
		return raw
	}
	return out
}

// leaveOut takes the unlisted object out of a list.
func (p *ownedPlatform) leaveOut(body any) {
	page, ok := body.(map[string]any)
	if !ok {
		return
	}
	for name, field := range page {
		if items, list := field.([]any); list && p.unlisted != "" {
			page[name] = slices.DeleteFunc(items, func(item any) bool {
				o, isObject := item.(map[string]any)
				return isObject && o["id"] == p.unlisted
			})
		}
	}
}

// goesAway returns 404 for reads of path after the specified number of
// additional reads.
func (p *ownedPlatform) goesAway(path string, reads int32) {
	var seen atomic.Int32
	p.hide = func(asked string) bool { return asked == path && seen.Add(1) > reads }
}

func unmark(v any) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			unmark(item)
		}
	case map[string]any:
		if name, ok := v["displayName"].(string); ok && strings.HasPrefix(name, markerPrefix) {
			delete(v, "displayName")
		}
		for _, item := range v {
			if _, list := item.([]any); list {
				unmark(item)
			}
		}
	}
}

func (p *ownedPlatform) edit(v any) {
	switch v := v.(type) {
	case []any:
		for _, item := range v {
			p.edit(item)
		}
	case map[string]any:
		if uid, ok := v["uid"].(string); ok && p.shown[uid] != nil {
			p.shown[uid](v)
			return
		}
		for _, item := range v {
			if _, list := item.([]any); list {
				p.edit(item)
			}
		}
	}
}

func (p *ownedPlatform) showAs(uid string, edit func(map[string]any)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.shown[uid]
	p.shown[uid] = func(body map[string]any) {
		if before != nil {
			before(body)
		}
		edit(body)
	}
}

// showTheTruth clears the response overrides keyed by UID.
func (p *ownedPlatform) showTheTruth() {
	p.mu.Lock()
	defer p.mu.Unlock()
	clear(p.shown)
}

// refuseReadsOf answers every read below path with a 403.
func (p *ownedPlatform) refuseReadsOf(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = append(p.refuse, path)
}

// allowReads ends what refuseReadsOf started.
func (p *ownedPlatform) allowReads() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refuse = nil
}

// interruptAfterCreate cancels the run on the first read after its create.
func (p *ownedPlatform) interruptAfterCreate(stop func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.created, p.interrupt = false, stop
}

// forget starts a new record, so the setup's own writes don't count.
func (p *ownedPlatform) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes, p.interrupt = nil, nil
}

func (p *ownedPlatform) gateNow() func(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.gate
}

func (p *ownedPlatform) openGate() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gate = nil
}

func (p *ownedPlatform) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.writes)
}

// must is a request of the test's own that has to succeed.
func (p *ownedPlatform) must(method, path string, body any) map[string]any {
	p.t.Helper()
	status, raw := p.call(method, path, body)
	if status/100 != 2 {
		p.t.Fatalf("%s %s answered %d: %s", method, path, status, raw)
	}
	var got map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &got); err != nil {
			p.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return got
}

// await reads path until the object is in state. "" waits for the 404.
func (p *ownedPlatform) await(path, state string) {
	p.t.Helper()
	const reads = 100 // More than the slowest object of the fake takes to settle.
	last := ""
	for range reads {
		status, raw := p.call(http.MethodGet, path, nil)
		var got struct{ State string }
		if status == http.StatusOK {
			if err := json.Unmarshal(raw, &got); err != nil {
				p.t.Fatal(err)
			}
		}
		gone := status == http.StatusNotFound
		if gone && state == "" || status == http.StatusOK && state != "" && got.State == state {
			return
		}
		last = fmt.Sprintf("%d %q", status, got.State)
	}
	p.t.Fatalf("%s never got to %q, the last read was %s", path, state, last)
}
