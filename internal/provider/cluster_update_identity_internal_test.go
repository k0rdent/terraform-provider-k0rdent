package provider

import (
	"context"
	"encoding/json"
	"errors"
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

func heldTestCluster(r *clusterResource, uid string) heldCluster {
	return heldCluster{r.meta.Client, clusterTarget{region: "test", project: "test"}, "c1", uid}
}

func TestHeldClusterPolicies(t *testing.T) {
	t.Parallel()
	completed := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mark := createRecord{UID: identityHeld, Execution: "create", CompletedAt: completed}
	stale := mark
	stale.Execution = "earlier"
	for _, tc := range []struct {
		name, held, uid string
		kind            clusterReadKind
		mark            createRecord
		deletes         bool
		destroyMessage  string
	}{
		{"same", identityHeld, identityHeld, clusterSame, createRecord{}, true, ""},
		{"another", identityHeld, identityOther, clusterAnother, createRecord{}, false, "is another cluster now"},
		{"no UID", identityHeld, "", clusterNoUID, createRecord{}, false, "returned no UID"},
		{"service 404", identityHeld, "", clusterGone, stale, false, ""},
		{"bare 404", identityHeld, "", clusterUnreadable, createRecord{}, false, "404"},
		{"transport error", identityHeld, "", clusterUnreadable, createRecord{}, false, "unexpected EOF"},
		{"unbound with UID", "", identityOther, clusterUnbound, createRecord{}, false, "import"},
		{"unbound without UID", "", "", clusterUnbound, createRecord{}, false, "import"},
		{"matching mark", identityHeld, identityHeld, clusterSame, mark, true, ""},
		{"stale mark", identityHeld, identityHeld, clusterSame, stale, false, "changed since the plan"},
		{"another with mark", identityHeld, identityOther, clusterAnother, mark, false, "changed since the plan"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			var reads, writes int
			busyStart := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if req.URL.Path != identityPath {
					t.Errorf("rejected body started an extra read at %s", req.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if req.Method == http.MethodDelete {
					writes++
					w.WriteHeader(http.StatusNoContent)
					return
				}
				reads++
				w.Header().Set("Date", completed.Format(http.TimeFormat))
				w.Header().Set("X-Request-ID", "req-held-read")
				switch tc.name {
				case "service 404":
					writeTestError(t, w, http.StatusNotFound, "fixture: gone")
				case "bare 404":
					w.WriteHeader(http.StatusNotFound)
				default:
					body := map[string]any{"id": "c1", "state": "failed", "operation": map[string]any{
						"executionId": "create", "status": "failed", "completedAt": completed,
					}}
					if tc.uid != "" {
						body["uid"] = tc.uid
					}
					if !tc.mark.failed() {
						body["state"] = "active"
					}
					if busyStart == reads {
						body["uid"], body["state"] = tc.held, "updating"
					}
					writeTestJSON(t, w, http.StatusOK, body)
				}
			}))
			t.Cleanup(server.Close)
			r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, 5*time.Second))
			var attempts int
			dropped := tc.name == "transport error"
			if dropped {
				client, err := k0rdent.New(server.URL, k0rdent.WithTransport(droppingTransport{base: testTransport(t), calls: &attempts}))
				if err != nil {
					t.Fatal(err)
				}
				r.meta.Client = client
			}
			ctx := context.Background()
			h := heldTestCluster(r, tc.held)
			a := h.get(ctx)
			if a.kind != tc.kind || a.uid != tc.uid {
				t.Fatalf("answer class = %v, UID = %q, want %v, %q", a.kind, a.uid, tc.kind, tc.uid)
			}
			attempts = 0
			body, response, raw, err := h.reader("poll")(ctx)
			var identity *clusterIdentityError
			rejected := tc.kind == clusterAnother || tc.kind == clusterNoUID
			accepted := tc.kind == clusterSame || tc.kind == clusterUnbound
			if errors.As(err, &identity) != rejected || (body != nil) != accepted || errors.Is(err, io.ErrUnexpectedEOF) != dropped {
				t.Errorf("strict poll: cluster returned %t, error %v", body != nil, err)
			}
			if !dropped && (response == nil || response.Header.Get("X-Request-ID") != "req-held-read" ||
				response.Header.Get("Date") != completed.Format(http.TimeFormat) || tc.name != "bare 404" && len(raw) == 0) {
				t.Errorf("poll changed the response: %v, body %q", response, raw)
			}
			if !accepted {
				attempts = 0
				resp := &resource.CreateResponse{}
				freshPrivate(t, &resp.Private, nil)
				c := clusterCreate{r: r, resp: resp}
				_, v := c.clusterCreateReadback(ctx, h, h.get(ctx), createEvidence(createRecord{}), createReadbackIntent{})
				text := diagText(v.diagnostics)
				if v.project || !v.diagnostics.HasError() || strings.Contains(text, "identity") != rejected ||
					strings.Contains(text, "reading it answered 404") != (tc.kind == clusterGone) ||
					dropped && !strings.Contains(text, "unexpected EOF") {
					t.Errorf("create readback diagnostics:\n%s", text)
				}
			}
			attempts = 0
			var countsDiag diag.Diagnostics
			if _, ok := r.settledCounts(ctx, h, &countsDiag); ok != accepted || strings.Contains(diagText(countsDiag), "identity") != rejected {
				t.Errorf("settled counts: accepted %t, diagnostics %v", ok, countsDiag)
			}
			if rejected {
				if err := r.waitForDeleted(ctx, h); err == nil || errors.Is(err, errHeldClusterGone) != (tc.kind == clusterAnother) {
					t.Errorf("delete poll: %v", err)
				}
				refused := &k0rdent.UpgradeClusterResponse{HTTPResponse: &http.Response{StatusCode: http.StatusConflict}}
				if again, _, err := r.afterRefusedUpgrade(ctx, h, refused, &upgradeBusy{}); again || err != nil {
					t.Errorf("upgrade refusal: resend %t, error %v", again, err)
				}
				mu.Lock()
				busyStart = reads + 1
				mu.Unlock()
				if again, _, err := r.afterRefusedUpgrade(ctx, h, refused, &upgradeBusy{}); again || err != nil {
					t.Errorf("busy upgrade refusal: replan %t, error %v", again, err)
				}
			}
			attempts = 0
			var ds diag.Diagnostics
			ctx = clusterDeleteContext(ctx, h, heldPin(ctx, nil, h.target, h.id, h.uid), tc.mark, false)
			waits := (&clusterDelete{r: r, h: h, onBusy: destroyCancels, keep: true, mark: tc.mark, diags: &ds}).start(ctx)
			mu.Lock()
			defer mu.Unlock()
			wantReads := 5
			if rejected {
				wantReads += 4
			} else if accepted {
				wantReads = 4
			} else if dropped {
				wantReads = 0
			}
			if tc.deletes {
				wantReads++
			}
			if waits != tc.deletes || writes > 1 || (writes == 1) != tc.deletes || reads != wantReads ||
				(tc.destroyMessage == "" && len(ds) != 0) || !strings.Contains(diagText(ds), tc.destroyMessage) {
				t.Errorf("%d reads, %d deletes, waits %t, diagnostics:\n%s", reads, writes, waits, diagText(ds))
			}
		})
	}
}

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
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, 5*time.Second))
	if p.retrying {
		rt := noWaitRetry(testTransport(t))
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
	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}, Private: req.Private}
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
		if failing == 1 && (!strings.Contains(text, "Could not read the cluster before updating it") || len(p.writes()) != 0) {
			t.Errorf("expected a failed preflight with no writes, got %v and %s", p.writes(), text)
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
			if strings.Contains(text, "before updating it") {
				t.Errorf("read after the write reported as preflight: %s", text)
			}
			if tc.name == "metadata confirm" && !strings.Contains(text, "Could not confirm the cluster state") {
				t.Errorf("missing confirmation failure: %s", text)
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
	resp := p.update(t, kept, with(kept, map[string]tftypes.Value{"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}))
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

func TestDestroySettingChangeDoesNotReadAFailedCluster(t *testing.T) {
	t.Parallel()
	p := &identityAPI{onGet: func(_ int, body map[string]any) int {
		body["state"] = "failed"
		body["operation"] = map[string]any{"executionId": "earlier", "status": "failed", "completedAt": "2026-01-01T00:00:00Z"}
		return http.StatusOK
	}}
	settings := func(busy string) map[string]tftypes.Value {
		return map[string]tftypes.Value{"uid": str(identityHeld), "display_name": str("old"), "state": str("failed"),
			onDestroyBusyAttribute: str(busy)}
	}
	resp := p.update(t, settings(destroyWaits), settings(destroyCancels))
	if p.gets != 0 || len(p.writes()) != 0 || resp.Diagnostics.HasError() {
		t.Fatalf("settings-only apply made %d reads, writes %v, diagnostics: %s", p.gets, p.writes(), diagText(resp.Diagnostics))
	}
	if got := recordedModel(t, resp); got.OnDestroyBusy.ValueString() != destroyCancels || got.State.ValueString() != failedState {
		t.Errorf("recorded state %s, on_destroy_busy %s", got.State, got.OnDestroyBusy)
	}
}

func TestResumeReadbackRejectsIdentityBeforeReadiness(t *testing.T) {
	t.Parallel()
	p := &identityAPI{groups: []any{}, onGet: func(n int, body map[string]any) int {
		switch n {
		case 1:
			body["state"] = "creating"
		case 3:
			body["uid"] = identityOther
			delete(body, "state")
		}
		return http.StatusOK
	}}
	kept := map[string]tftypes.Value{"uid": str(identityHeld), "state": str("creating"), onCreateTimeoutAttribute: str(createTimeoutKeeps)}
	resp := p.update(t, kept, with(kept, map[string]tftypes.Value{"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}))
	text := diagText(resp.Diagnostics)
	if calls := p.writes(); p.gets != 3 || len(calls) != 0 || len(resp.Diagnostics.Errors()) != 1 || !strings.Contains(text, "readback returned UID") {
		t.Errorf("after %d reads and writes %v:\n%s", p.gets, calls, text)
	}
	if got := recordedModel(t, resp); got.State.ValueString() != "creating" || got.UID.ValueString() != identityHeld {
		t.Errorf("recorded state %s and UID %s, want the last confirmed row", got.State, got.UID)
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

func TestHeldDeleteResend(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status, deletes int
		after           string
		always, waits   bool
		diagnostic      string
	}{
		{504, 1, "another UID", false, false, "is another cluster now"},
		{504, 1, "gone", false, false, ""},
		{504, 1, "deleting", false, true, ""},
		{429, 2, "active", false, true, ""},
		{429, 1, "another UID", false, false, "is another cluster now"},
		{502, 2, "active", false, true, ""},
		{504, 2, "failed", false, true, ""},
		{0, 2, "active", false, true, ""},
		{504, maxDeleteAsks, "active", true, false, wantDeleteRetryAdvice},
		{503, 0, "active", true, false, "503"},
	} {
		t.Run(fmt.Sprintf("%d then %s, repeated %t", tc.status, tc.after, tc.always), func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			reads, deletes, lastConfirmation := 0, 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				if r.Method == http.MethodDelete {
					if reads <= lastConfirmation {
						t.Error("DELETE went out without a new confirming read")
					}
					lastConfirmation = reads
					deletes++
					if deletes > 1 && !tc.always {
						w.WriteHeader(http.StatusNoContent)
					} else if tc.status == 0 {
						loseAnswer(t, w)
					} else {
						writeTestError(t, w, tc.status, "fixture: DELETE not confirmed")
					}
					return
				}
				reads++
				state, uid := "active", identityHeld
				if deletes > 0 {
					switch tc.after {
					case "gone":
						writeTestError(t, w, http.StatusNotFound, "fixture: gone")
						return
					case "another UID":
						uid = identityOther
					default:
						state = tc.after
					}
				}
				writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "c1", "uid": uid, "state": state})
			}))
			t.Cleanup(server.Close)
			rt := noWaitRetry(testTransport(t))
			client, err := k0rdent.New(server.URL, k0rdent.WithTransport(rt))
			if err != nil {
				t.Fatal(err)
			}
			r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test",
				Wait: waitConfig{Timeout: 5 * time.Second, Interval: time.Millisecond}})
			var diags diag.Diagnostics
			h := heldTestCluster(r, identityHeld)
			ctx := clusterDeleteContext(t.Context(), h, heldPin(t.Context(), nil, h.target, h.id, h.uid), createRecord{}, false)
			waits := (&clusterDelete{r: r, h: h, onBusy: destroyCancels, keep: true, diags: &diags}).start(ctx)
			mu.Lock()
			defer mu.Unlock()
			want := tc.deletes
			if tc.status == 503 {
				want = rt.retries + 1
			}
			text := diagText(diags)
			if deletes != want || waits != tc.waits || diags.HasError() != tc.always ||
				(len(diags.Warnings()) > 0) != (tc.after == "another UID") || !strings.Contains(text, tc.diagnostic) {
				t.Errorf("sent %d deletes, want %d, waits %t, diagnostics:\n%s", deletes, want, waits, text)
			}
			if tc.status == http.StatusGatewayTimeout && tc.always {
				wantAdvice := repeatedClusterDeleteAdvice(tc.after)
				if got := lastDiagnosticParagraph(text); got != wantAdvice {
					t.Errorf("lost-delete advice = %q, want %q", got, wantAdvice)
				}
			}
		})
	}
}

type lostReplacementDeleteFixture struct {
	t       *testing.T
	record  createRecord
	mu      sync.Mutex
	writes  []string
	dropped bool
	reread  bool
}

func (f *lostReplacementDeleteFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/auth/token"):
		writeTestJSON(f.t, w, http.StatusOK, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
	case req.Method == http.MethodGet && req.URL.Path == identityPath:
		completed := f.record.CompletedAt
		if f.dropped {
			completed = completed.Add(time.Second)
			f.reread = true
		}
		body := keptPlatformBody()
		body["state"] = failedState
		body["stateReason"] = "RESERVATION_FAILED"
		body["operation"] = map[string]any{
			"executionId": f.record.Execution, "status": "failed", "completedAt": completed,
		}
		writeTestJSON(f.t, w, http.StatusOK, body)
	case req.Method == http.MethodGet:
		writeTestJSON(f.t, w, http.StatusOK, map[string]any{"items": []any{}, "events": []any{}})
	default:
		f.writes = append(f.writes, req.Method+" "+req.URL.Path)
		if req.Method != http.MethodDelete || req.URL.Path != identityPath || f.dropped {
			writeTestError(f.t, w, http.StatusBadRequest, "unexpected write")
			return
		}
		f.dropped = loseAnswer(f.t, w)
	}
}

func TestSavedClusterReplacementRefusesDeleteResendAfterCompletionChanges(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	record := createRecord{UID: identityHeld, Execution: pendingExecution, CompletedAt: pendingCompleted}
	fixture := &lostReplacementDeleteFixture{t: t, record: record}
	server := httptest.NewServer(fixture)
	t.Cleanup(server.Close)

	run := newProtocolRun(t, server.URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
		"display_name": str("old"), "node_pool": workersValue(1), onCreateTimeoutAttribute: str(createTimeoutKeeps),
	}, nil)
	prior, uidPrivate := failedClusterPrior(t, run)
	var keys memPrivate
	if decodeErr := json.Unmarshal(uidPrivate, &keys); decodeErr != nil {
		t.Fatal(decodeErr)
	}
	if ds := record.save(ctx, keys); ds.HasError() {
		t.Fatal(ds)
	}
	private, err := json.Marshal(keys)
	if err != nil {
		t.Fatal(err)
	}
	refreshed, refreshedPrivate := run.read(prior, private)
	plan := run.plan(refreshed, refreshedPrivate)
	if len(plan.replace) != 1 || plan.replace[0].String() != tftypes.NewAttributePath().WithAttributeName(nameState).String() {
		t.Fatalf("replacement paths = %v, want only state", plan.replace)
	}
	fixture.mu.Lock()
	writesBeforeApply := len(fixture.writes)
	fixture.mu.Unlock()
	if writesBeforeApply != 0 {
		t.Fatalf("writes before apply = %d, want none", writesBeforeApply)
	}

	// Terraform begins a destroy-first replacement by applying a null planned state.
	got := run.destroy(refreshed, plan.private)
	fixture.mu.Lock()
	if len(fixture.writes) != 1 || fixture.writes[0] != "DELETE "+identityPath || !fixture.dropped || !fixture.reread {
		t.Errorf("writes = %v, reply lost = %t, changed completion read = %t; want one DELETE followed by a read of changed proof", fixture.writes, fixture.dropped, fixture.reread)
	}
	fixture.mu.Unlock()

	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !strings.HasPrefix(errs[0], "Could not delete the cluster: ") {
		t.Fatalf("expected one delete error, got %s", protoDiagText(got.diags))
	}
	containsAll(t, "the delete refusal", errs[0], "EOF", "the cluster stays in state", "make a new plan and apply it")
	if !got.state.Equal(refreshed) || protocolPrivateUID(t, got.private) != identityHeld {
		t.Fatal("the refused delete did not retain the original failed row and UID")
	}
	if proof := protocolCreateRecord(t, got.private); proof.UID != record.UID || proof.Execution != record.Execution || !proof.CompletedAt.Equal(record.CompletedAt) {
		t.Errorf("retained create record = %+v, want UID, execution and completion from %+v", proof, record)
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
	resp := p.update(t, kept, with(kept, map[string]tftypes.Value{"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)}))
	text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
	if !strings.Contains(text, "The cluster was deleted while its create was waited for") || strings.Contains(text, "create failed") ||
		strings.Contains(text, "-replace") || len(p.writes()) != 0 {
		t.Errorf("a resume that read `deleted` gave:\n%s", text)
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
