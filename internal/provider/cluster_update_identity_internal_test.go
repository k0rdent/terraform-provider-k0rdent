package provider

import (
	"context"
	"encoding/json"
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

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

const (
	identityHeld  = "00000000-0000-4000-8000-000000000009"
	identityOther = "00000000-0000-4000-8000-000000000123"
	identityPath  = "/v1/regions/test/projects/test/compute/clusters/c1"
)

// identityAPI answers every request with the cluster, and lets a test rewrite
// the nth read of the cluster itself or answer it with a status.
type identityAPI struct {
	mu     sync.Mutex
	gets   int
	calls  []string
	groups []any
	onGet  func(n int, body map[string]any) int
	// onWrite, when set, answers the nth write with a status.
	onWrite func(n int) int
	// retrying sends through the provider's retry layer.
	retrying bool
}

func (p *identityAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		body := map[string]any{
			"id": "c1", "clusterType": "/v1/regions/test/compute/cluster-types/test",
			"nodePools": []any{}, "nodeCount": 0, "state": "active", "securityGroups": p.groups,
			"displayName": "old", "selfLink": identityPath, "uid": identityHeld,
			"createdAt": "2026-09-22T00:00:00Z", "updatedAt": "2026-09-22T00:00:00Z",
			"health": map[string]string{"state": "unknown"},
		}
		status := http.StatusOK
		switch {
		case r.Method == http.MethodGet && r.URL.Path == identityPath:
			p.gets++
			if p.onGet != nil {
				status = p.onGet(p.gets, body)
			}
		case r.Method != http.MethodGet:
			raw, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			p.calls = append(p.calls, r.Method+" "+r.URL.Path+" "+string(raw))
			if p.onWrite != nil {
				if status = p.onWrite(len(p.calls)); status >= 400 {
					writeTestError(t, w, status, "fixture: refused")
					return
				}
			}
			var sent map[string]any
			if err := json.Unmarshal(raw, &sent); err != nil {
				t.Error(err)
			}
			if groups, ok := sent["securityGroups"].([]any); ok {
				p.groups = groups
				status = http.StatusAccepted
			}
		}
		if status >= 400 {
			writeTestError(t, w, status, "fixture: refused")
			return
		}
		writeTestJSON(t, w, status, body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (p *identityAPI) update(t *testing.T, state, plan map[string]tftypes.Value) resource.UpdateResponse {
	t.Helper()
	server := p.server(t)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, 5*time.Second)}
	if p.retrying {
		rt := newRateLimitTransport(testTransport(t))
		rt.jitter = func(time.Duration) time.Duration { return 0 }
		client, err := k0rdent.New(server.URL, k0rdent.WithTransport(rt))
		if err != nil {
			t.Fatal(err)
		}
		r.meta.Client = client
	}
	stateRaw, s := testValue(t, r, existingCluster(state))
	planRaw, _ := testValue(t, r, existingCluster(plan))
	req := resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(context.Background(), req.Private, identityHeld); d.HasError() {
		t.Fatal(d)
	}
	// As the framework does, the response starts as the plan.
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), req, &resp)
	return resp
}

func (p *identityAPI) writes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func recordedModel(t *testing.T, resp resource.UpdateResponse) clusterModel {
	t.Helper()
	var got clusterModel
	if d := resp.State.Get(context.Background(), &got); d.HasError() {
		t.Fatal(d)
	}
	return got
}

// A failed read anywhere in a metadata update keeps the observed row. None
// records an empty model.
func TestUpdateReadFailureKeepsTheObservedRow(t *testing.T) {
	t.Parallel()
	for _, failing := range []int{1, 2} {
		p := &identityAPI{groups: []any{}, onGet: func(n int, _ map[string]any) int {
			if n == failing {
				return http.StatusForbidden
			}
			return http.StatusOK
		}}
		resp := p.update(t,
			map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active")},
			map[string]tftypes.Value{"display_name": str("new"), "uid": str(identityHeld), "state": str("active")})
		text := diagText(resp.Diagnostics)
		if !resp.Diagnostics.HasError() || strings.Contains(text, "Value Conversion Error") {
			t.Fatalf("read %d answering 403 gave:\n%s", failing, text)
		}
		got := recordedModel(t, resp)
		if got.ID.ValueString() != "c1" || got.UID.ValueString() != identityHeld || got.DisplayName.ValueString() != "old" {
			t.Errorf("read %d answering 403 recorded id %s, UID %s, display_name %s, want the observed row", failing, got.ID, got.UID, got.DisplayName)
		}
	}
}

// The preflight's one read is the only check before the metadata write.
func TestUpdatePreflightRefusesAnotherUID(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
		if n == 1 {
			body["uid"] = identityOther
		}
		return http.StatusOK
	}}
	resp := p.update(t,
		map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active")},
		map[string]tftypes.Value{"display_name": str("new"), "uid": str(identityHeld), "state": str("active")})
	if calls := p.writes(); len(calls) != 0 || !strings.Contains(diagText(resp.Diagnostics), "update preflight returned UID") {
		t.Errorf("calls %v after the preflight read another UID:\n%s", calls, diagText(resp.Diagnostics))
	}
	if got := recordedModel(t, resp); got.DisplayName.ValueString() != "old" {
		t.Errorf("refusal recorded display_name %s, want the observed \"old\"", got.DisplayName)
	}
}

// After the preflight, a resumed create's poll that reads another UID
// `failed` refuses, rather than report the held cluster's create as failed.
func TestResumePollRefusesAnotherUID(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
		body["state"] = "creating"
		if n > 1 {
			body["uid"], body["state"], body["stateReason"] = identityOther, "failed", "RESERVATION_FAILED"
		}
		return http.StatusOK
	}}
	kept := map[string]tftypes.Value{"uid": str(identityHeld), "state": str("creating"), onCreateTimeoutAttribute: str(createTimeoutKeeps)}
	resp := p.update(t, kept, kept)
	text := diagText(resp.Diagnostics)
	if p.gets < 2 || !strings.Contains(text, "Could not confirm the cluster's identity") || strings.Contains(text, "create failed") {
		t.Errorf("after %d reads, a poll of another failed UID gave:\n%s", p.gets, text)
	}
	if calls := p.writes(); len(calls) != 0 {
		t.Errorf("the refused resume sent %v", calls)
	}
}

// A refusal after a write says which writes went: the read before the next
// write, or the poll after the last, answers another UID.
func TestRefusalAfterAWriteSaysWhatWasSent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		state, plan map[string]tftypes.Value
		writes      int
		want        string
	}{
		{"metadata", map[string]tftypes.Value{"display_name": str("old"), "security_groups": stringList("a")},
			map[string]tftypes.Value{"display_name": str("new"), "security_groups": stringList("b")},
			1, "The metadata update was sent. Nothing more was written. Plan again"},
		{"security groups", map[string]tftypes.Value{"display_name": str("old"), "security_groups": stringList("a")},
			map[string]tftypes.Value{"display_name": str("old"), "security_groups": stringList("b")},
			1, "The security group update was sent. Nothing more was written. Plan again"},
		{"storage", map[string]tftypes.Value{"display_name": str("old"), "storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 10)},
			map[string]tftypes.Value{"display_name": str("old"), "storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 20)},
			1, "The storage raise was sent. Nothing more was written. Plan again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &identityAPI{groups: []any{"a"}}
			p.onGet = func(_ int, body map[string]any) int {
				body["storage"] = map[string]any{"ceilingGiB": 10}
				if len(p.calls) > 0 {
					body["uid"] = identityOther
				}
				return http.StatusOK
			}
			for _, m := range []map[string]tftypes.Value{tc.state, tc.plan} {
				m["uid"], m["state"] = str(identityHeld), str("active")
			}
			resp := p.update(t, tc.state, tc.plan)
			text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
			if calls := p.writes(); len(calls) != tc.writes {
				t.Fatalf("calls = %v, want %d", calls, tc.writes)
			}
			if strings.Count(text, tc.want) != 1 || strings.Contains(text, "Nothing was written") {
				t.Errorf("the refusal after the write says:\n%s", text)
			}
		})
	}
}

// Any read or wait error after a write says what was sent, once.
func TestReadErrorAfterAWriteSaysWhatWasSent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		state, plan map[string]tftypes.Value
		failing     int // the read after the write that answers 403
		want        string
	}{
		// Metadata alone: read 1 is the confirm, 2 the poll and 3 the final readback.
		{"metadata confirm", map[string]tftypes.Value{"display_name": str("old")}, map[string]tftypes.Value{"display_name": str("new")},
			1, "The metadata update was sent. Nothing more was written. Plan again"},
		{"metadata poll", map[string]tftypes.Value{"display_name": str("old")}, map[string]tftypes.Value{"display_name": str("new")},
			2, "The metadata update was sent. Nothing more was written. Plan again"},
		{"metadata readback", map[string]tftypes.Value{"display_name": str("old")}, map[string]tftypes.Value{"display_name": str("new")},
			3, "The metadata update was sent. Nothing more was written. Plan again"},
		{"metadata then groups", map[string]tftypes.Value{"display_name": str("old"), "security_groups": stringList("a")},
			map[string]tftypes.Value{"display_name": str("new"), "security_groups": stringList("b")},
			1, "The metadata update was sent. Nothing more was written. Plan again"},
		{"storage wait", map[string]tftypes.Value{"display_name": str("old"), "storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 10)},
			map[string]tftypes.Value{"display_name": str("old"), "storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 20)},
			1, "The storage raise was sent. Nothing more was written. Plan again"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := &identityAPI{groups: []any{"a"}}
			after := 0
			p.onGet = func(_ int, body map[string]any) int {
				body["storage"] = map[string]any{"ceilingGiB": 10}
				if len(p.calls) > 0 {
					if after++; after == tc.failing {
						return http.StatusForbidden
					}
				}
				return http.StatusOK
			}
			for _, m := range []map[string]tftypes.Value{tc.state, tc.plan} {
				m["uid"], m["state"] = str(identityHeld), str("active")
			}
			resp := p.update(t, tc.state, tc.plan)
			text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
			if calls := p.writes(); len(calls) != 1 {
				t.Fatalf("calls = %v, want one write", calls)
			}
			if !resp.Diagnostics.HasError() || strings.Count(text, tc.want) != 1 {
				t.Errorf("the read error after the write says:\n%s", text)
			}
		})
	}
}

func TestWrittenSoFarNamesEveryWrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if got := writtenSoFar(ctx); got != "Nothing was written." {
		t.Errorf("untracked = %q", got)
	}
	ctx = trackSent(ctx)
	for _, what := range []string{"metadata update", "security group update", "security group update", "scale request"} {
		noteSent(ctx, what)
	}
	if got, want := writtenSoFar(ctx), "The metadata update, the security group update and the scale request were sent. Nothing more was written."; got != want {
		t.Errorf("writtenSoFar = %q, want %q", got, want)
	}
}

// A resumed create's poll that answers 403 is no failed create: the error
// names the cause and says a same-configuration plan waits again.
func TestResumeReadErrorIsNoFailedCreate(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
		body["state"] = "creating"
		if n > 1 {
			return http.StatusForbidden
		}
		return http.StatusOK
	}}
	kept := map[string]tftypes.Value{"uid": str(identityHeld), "state": str("creating"), onCreateTimeoutAttribute: str(createTimeoutKeeps)}
	resp := p.update(t, kept, kept)
	text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
	if p.gets < 2 || !strings.Contains(text, "Could not finish waiting for the cluster's create") ||
		!strings.Contains(text, "Plan again with the same configuration") || strings.Contains(text, "create failed") ||
		strings.Contains(text, "-replace") || strings.Contains(text, "allow_replace") {
		t.Errorf("after %d reads, a 403 on the resume poll gave:\n%s", p.gets, text)
	}
	if calls := p.writes(); len(calls) != 0 {
		t.Errorf("the resume sent %v", calls)
	}
}

// A refused confirm after a resumed create keeps the settled readback: its
// state and the observed metadata, never the plan's unwritten values.
func TestRefusedConfirmAfterAResumeKeepsTheSettledReadback(t *testing.T) {
	t.Parallel()
	for _, fault := range []string{"another UID", "404", "403"} {
		t.Run(fault, func(t *testing.T) {
			t.Parallel()
			// Read 1 is the preflight, 2 the resume poll, 3 its readback and 4 the confirm.
			p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
				body["displayName"] = "observed"
				if n == 1 {
					body["state"] = "creating"
				}
				if n < 4 {
					return http.StatusOK
				}
				switch fault {
				case "404":
					return http.StatusNotFound
				case "403":
					return http.StatusForbidden
				}
				body["uid"] = identityOther
				return http.StatusOK
			}}
			kept := func(name string) map[string]tftypes.Value {
				return map[string]tftypes.Value{"display_name": str(name), "uid": str(identityHeld), "state": str("creating"),
					onCreateTimeoutAttribute: str(createTimeoutKeeps)}
			}
			resp := p.update(t, kept("old"), kept("new"))
			if calls := p.writes(); p.gets != 4 || len(calls) != 0 || !resp.Diagnostics.HasError() {
				t.Fatalf("after %d reads, writes %v:\n%s", p.gets, calls, diagText(resp.Diagnostics))
			}
			if got := recordedModel(t, resp); got.State.ValueString() != "active" || got.DisplayName.ValueString() != "observed" ||
				got.UID.ValueString() != identityHeld {
				t.Errorf("recorded state %s, display_name %s, UID %s, want the settled readback", got.State, got.DisplayName, got.UID)
			}
		})
	}
}

// A held cluster's DELETE is never resent blind. After a gateway timeout, a
// read of the held UID says what happened: another cluster under the id, or
// none, ends the destroy, and a delete under way is waited for. After a 429,
// the DELETE goes again only once a read confirms the held UID.
func TestAHeldDeleteIsReadBeforeAnythingMore(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		first   int
		after   string // what reads after the first DELETE find
		deletes int
		waits   bool
		warning bool
	}{
		{http.StatusGatewayTimeout, "another UID", 1, false, true},
		{http.StatusGatewayTimeout, "404", 1, false, false},
		{http.StatusGatewayTimeout, "deleting", 1, true, false},
		{http.StatusTooManyRequests, "held", 2, true, false},
		{http.StatusTooManyRequests, "another UID", 1, false, true},
	} {
		t.Run(fmt.Sprintf("%d then %s", tc.first, tc.after), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			deletes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodDelete {
					if deletes++; deletes == 1 {
						writeTestError(t, w, tc.first, "fixture: no answer")
						return
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				body := map[string]any{"id": "c1", "uid": identityHeld, "state": "active"}
				switch {
				case deletes == 0, tc.after == "held":
				case tc.after == "404":
					writeTestError(t, w, http.StatusNotFound, "fixture: gone")
					return
				case tc.after == "deleting":
					body["state"] = "deleting"
				default:
					body["uid"] = identityOther
				}
				writeTestJSON(t, w, http.StatusOK, body)
			}))
			t.Cleanup(server.Close)
			rt := newRateLimitTransport(testTransport(t))
			rt.jitter = func(time.Duration) time.Duration { return 0 }
			client, err := k0rdent.New(server.URL, k0rdent.WithTransport(rt))
			if err != nil {
				t.Fatal(err)
			}
			r := &clusterResource{meta: &Meta{Client: client, Region: "test", Project: "test",
				Wait: waitConfig{Timeout: 5 * time.Second, Interval: time.Millisecond}}}
			var diags diag.Diagnostics
			waits := r.startDelete(context.Background(), clusterTarget{region: "test", project: "test"}, "c1", identityHeld,
				destroyCancels, true, failedCreateMark{}, &diags)
			mu.Lock()
			defer mu.Unlock()
			if deletes != tc.deletes || waits != tc.waits || diags.HasError() || (len(diags.Warnings()) > 0) != tc.warning {
				t.Errorf("deletes %d, waits %t, diagnostics:\n%s", deletes, waits, diagText(diags))
			}
		})
	}
}

// An update of a held cluster resends a PATCH only after a 429 or a 503,
// which the contract says changed nothing on updateCluster, and only once a
// read confirms the held UID. A 504 may have been acted on, so it's reported
// for a re-plan.
func TestAHeldClusterUpdateResendsOnlyAfterADeferral(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		first   int
		another bool
		writes  int
		fails   bool
	}{
		{http.StatusTooManyRequests, false, 2, false},
		{http.StatusTooManyRequests, true, 1, true},
		{http.StatusServiceUnavailable, false, 2, false},
		{http.StatusServiceUnavailable, true, 1, true},
		{http.StatusGatewayTimeout, false, 1, true},
	} {
		p := &identityAPI{groups: []any{}, retrying: true, onWrite: func(n int) int {
			if n == 1 {
				return tc.first
			}
			return http.StatusOK
		}}
		p.onGet = func(_ int, body map[string]any) int {
			if tc.another && len(p.calls) > 0 {
				body["uid"] = identityOther
			}
			return http.StatusOK
		}
		resp := p.update(t,
			map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active")},
			map[string]tftypes.Value{"display_name": str("new"), "uid": str(identityHeld), "state": str("active")})
		if calls := p.writes(); len(calls) != tc.writes || resp.Diagnostics.HasError() != tc.fails {
			t.Errorf("a PATCH answered %d (another UID %t) was sent %d times:\n%s", tc.first, tc.another, len(calls),
				diagText(resp.Diagnostics))
		}
	}
}

// A storage raise the platform answers 409 waits on reads of the held UID
// only, so a cluster made under the id since is never sent the raise again.
func TestAStorageRaiseWaitsOnlyOnTheHeldUID(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onWrite: func(n int) int {
		if n == 1 {
			return http.StatusConflict
		}
		return http.StatusOK
	}}
	p.onGet = func(_ int, body map[string]any) int {
		body["storage"] = map[string]any{"ceilingGiB": 10}
		if len(p.calls) > 0 {
			body["uid"] = identityOther
		}
		return http.StatusOK
	}
	resp := p.update(t,
		map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active"),
			"storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 10)},
		map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active"),
			"storage_ceiling_gib": tftypes.NewValue(tftypes.Number, 20)})
	text := diagText(resp.Diagnostics)
	if calls := p.writes(); len(calls) != 1 || !strings.Contains(text, "returned UID") {
		t.Errorf("writes %v after the wait read another UID:\n%s", calls, text)
	}
}

// A resumed create that reads `deleted` isn't a failed create: only a
// `failed` read is.
func TestAResumeThatReadsDeletedIsNoFailedCreate(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
		body["state"] = "creating"
		if n > 1 {
			body["state"] = "deleted"
		}
		return http.StatusOK
	}}
	kept := map[string]tftypes.Value{"uid": str(identityHeld), "state": str("creating"), onCreateTimeoutAttribute: str(createTimeoutKeeps)}
	resp := p.update(t, kept, kept)
	text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
	if !strings.Contains(text, "The cluster was deleted while its create was waited for") || strings.Contains(text, "create failed") ||
		strings.Contains(text, "-replace") || len(p.writes()) != 0 {
		t.Errorf("a resume that read `deleted` gave:\n%s", text)
	}
}

// A held cluster's DELETE that met a 502, a 504 or a dropped connection, and
// that a read then finds still settled under the held UID, landed nothing, so
// it's sent again, at most maxDeleteAsks times in all.
func TestAnUnansweredHeldDeleteIsSentAgainWhenNothingLanded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		first   int // 0 drops the connection
		state   string
		always  bool // every DELETE goes unanswered
		deletes int
		waits   bool
	}{
		{"502 active", http.StatusBadGateway, "active", false, 2, true},
		{"504 failed", http.StatusGatewayTimeout, "failed", false, 2, true},
		{"drop active", 0, "active", false, 2, true},
		{"504 every time", http.StatusGatewayTimeout, "active", true, maxDeleteAsks, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			deletes := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodDelete {
					if deletes++; deletes == 1 || tc.always {
						if tc.first == 0 {
							hijacker, ok := w.(http.Hijacker)
							if !ok {
								t.Error("the test server can't drop a connection")
								return
							}
							conn, _, err := hijacker.Hijack()
							if err != nil {
								t.Error(err)
								return
							}
							_ = conn.Close()
							return
						}
						writeTestError(t, w, tc.first, "fixture: no answer")
						return
					}
					w.WriteHeader(http.StatusNoContent)
					return
				}
				writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": tc.state})
			}))
			t.Cleanup(server.Close)
			rt := newRateLimitTransport(testTransport(t))
			rt.jitter = func(time.Duration) time.Duration { return 0 }
			client, err := k0rdent.New(server.URL, k0rdent.WithTransport(rt))
			if err != nil {
				t.Fatal(err)
			}
			r := &clusterResource{meta: &Meta{Client: client, Region: "test", Project: "test",
				Wait: waitConfig{Timeout: 5 * time.Second, Interval: time.Millisecond}}}
			var diags diag.Diagnostics
			waits := r.startDelete(context.Background(), clusterTarget{region: "test", project: "test"}, "c1", identityHeld,
				destroyCancels, true, failedCreateMark{}, &diags)
			mu.Lock()
			defer mu.Unlock()
			text := strings.Join(strings.Fields(diagText(diags)), " ")
			if deletes != tc.deletes || waits != tc.waits || diags.HasError() != tc.always ||
				tc.always && !strings.Contains(text, "Run `terraform destroy` again") {
				t.Errorf("deletes %d, waits %t, diagnostics:\n%s", deletes, waits, text)
			}
		})
	}
}

// An update's PATCH the platform deferred isn't resent when the read before
// the resend finds no cluster under the id, and the error says it's gone.
func TestADeferredUpdateIsNotResentToAGoneCluster(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, retrying: true, onWrite: func(int) int { return http.StatusTooManyRequests }}
	p.onGet = func(int, map[string]any) int {
		if len(p.calls) > 0 {
			return http.StatusNotFound
		}
		return http.StatusOK
	}
	resp := p.update(t,
		map[string]tftypes.Value{"display_name": str("old"), "uid": str(identityHeld), "state": str("active")},
		map[string]tftypes.Value{"display_name": str("new"), "uid": str(identityHeld), "state": str("active")})
	if calls := p.writes(); len(calls) != 1 || !strings.Contains(diagText(resp.Diagnostics), "the cluster is gone") {
		t.Errorf("writes %v:\n%s", calls, diagText(resp.Diagnostics))
	}
}

// A failed-create replacement's delete reads the mark before it sends: a
// cluster that still has the held UID but another failed operation since the
// plan is sent nothing.
func TestAReplacementDeleteChecksTheFailedCreateMark(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	deletes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			deletes++
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "failed",
			"operation": map[string]any{"executionId": "later", "status": "failed", "completedAt": "2026-01-02T00:00:00Z"}})
	}))
	t.Cleanup(server.Close)
	r := &clusterResource{meta: testClusterMeta(t, server.URL, 5*time.Second)}
	mark := failedCreateMark{UID: identityHeld, Execution: "original", CompletedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	var diags diag.Diagnostics
	r.startDelete(context.Background(), clusterTarget{region: "test", project: "test"}, "c1", identityHeld,
		destroyCancels, true, mark, &diags)
	mu.Lock()
	defer mu.Unlock()
	if deletes != 0 || !strings.Contains(diagText(diags), "changed since the plan") {
		t.Errorf("deletes %d:\n%s", deletes, diagText(diags))
	}
}

// A held DELETE the platform keeps answering 503 is resent by the transport
// as far as it goes, after a read each time, and then reported. The destroy
// doesn't start the transport's resends over again.
func TestAHeldDeleteThatKeepsMeetingA503IsReported(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	deletes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodDelete {
			deletes++
			writeTestError(t, w, http.StatusServiceUnavailable, "fixture: unavailable")
			return
		}
		writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": identityHeld, "state": "active"})
	}))
	t.Cleanup(server.Close)
	rt := newRateLimitTransport(testTransport(t))
	rt.jitter = func(time.Duration) time.Duration { return 0 }
	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(rt))
	if err != nil {
		t.Fatal(err)
	}
	r := &clusterResource{meta: &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: 5 * time.Second, Interval: time.Millisecond}}}
	var diags diag.Diagnostics
	r.startDelete(context.Background(), clusterTarget{region: "test", project: "test"}, "c1", identityHeld,
		destroyCancels, true, failedCreateMark{}, &diags)
	mu.Lock()
	defer mu.Unlock()
	if deletes != rt.retries+1 || !diags.HasError() || !strings.Contains(diagText(diags), "503") {
		t.Errorf("deletes %d, want %d:\n%s", deletes, rt.retries+1, diagText(diags))
	}
}
