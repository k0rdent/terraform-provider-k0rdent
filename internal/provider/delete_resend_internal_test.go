package provider

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// resentDeleteAPI is one resource whose first DELETE is acted on but answered
// by the gateway with a 504, the way a backend that took too long to answer
// leaves it. A read immediately after the 504 can still say `active`. With
// no progress visible, the retry layer sends the DELETE again. The repeated
// request gets the answer its contract documents. Once a read says `deleting`,
// subsequent reads return 404.
type resentDeleteAPI struct {
	body func(state string) map[string]any
	// refusal is how the resent DELETE is refused: a 409, or for a kind
	// whose contract answers a repeated delete with 204, that.
	refusal int

	mu            sync.Mutex
	state         string
	deletes       int
	deleteIDs     []string
	reads         int
	staleReadback bool
	visibleAtGate bool
	calls         []string
}

func (a *resentDeleteAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(a.handler(t))
	t.Cleanup(server.Close)
	return server
}

func (a *resentDeleteAPI) handler(t *testing.T) http.Handler {
	return withProjectHostingRegion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		switch r.Method {
		case http.MethodDelete:
			a.deleteIDs = append(a.deleteIDs, r.Header.Get("X-Request-ID"))
			a.serveDelete(t, w)
		case http.MethodGet:
			a.serveGet(t, w)
		default:
			writeTestError(t, w, http.StatusMethodNotAllowed, r.Method+" "+r.URL.Path)
		}
	}))
}

func (a *resentDeleteAPI) serveDelete(t *testing.T, w http.ResponseWriter) {
	a.deletes++
	switch {
	case a.state == "":
		a.calls = append(a.calls, "DELETE 404")
		writeTestError(t, w, http.StatusNotFound, "not found")
	case a.deletes == 1:
		a.calls = append(a.calls, "DELETE 504")
		a.state = "deleting"
		w.WriteHeader(http.StatusGatewayTimeout)
	case a.refusal == http.StatusNoContent:
		a.calls = append(a.calls, "DELETE 204")
		w.WriteHeader(http.StatusNoContent)
	default:
		a.calls = append(a.calls, "DELETE 409")
		message := "conflict: it is deleting and cannot be deleted yet"
		if a.state != "deleting" {
			// An `active` group whose credentials can't be revoked yet.
			message = "credentials distributed to this resource are being changed, " +
				"so retry the delete after the Retry-After interval"
		}
		writeTestJSON(t, w, http.StatusConflict, map[string]any{"error": map[string]any{
			"code": http.StatusConflict, "requestId": "req-409",
			"message": message,
			"details": []map[string]any{{"reason": "CONFLICT_IN_USE"}},
		}})
	}
}

func (a *resentDeleteAPI) serveGet(t *testing.T, w http.ResponseWriter) {
	a.reads++
	if a.state == "" {
		a.calls = append(a.calls, "GET 404")
		writeTestError(t, w, http.StatusNotFound, "not found")
		return
	}
	observed := a.state
	if observed == "deleting" && a.deletes == 1 && a.staleReadback {
		observed = "active"
		a.staleReadback = !a.visibleAtGate
	}
	a.calls = append(a.calls, "GET "+observed)
	body := a.body(observed)
	if body["uid"] == nil {
		body["uid"] = identityHeld
	}
	writeTestJSON(t, w, http.StatusOK, body)
	if observed == "deleting" {
		a.state = ""
	}
}

// resendingMeta is a client whose transport is the provider's own retry layer,
// so the 504 is resent the way it is in a real apply, without the sleeps.
func resendingMeta(t *testing.T, endpoint string) *Meta {
	t.Helper()
	rt, _ := fastTransport(t)
	return resendMetaWithTransport(t, endpoint, rt)
}

func resendMetaWithTransport(t *testing.T, endpoint string, transport http.RoundTripper) *Meta {
	t.Helper()
	client, err := k0rdent.New(endpoint, k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatalf("new test client: %v", err)
	}
	return &Meta{
		Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Minute, Interval: time.Microsecond, ProvisionalFailureWindow: time.Minute},
	}
}

func stateBody(field string) func(string) map[string]any {
	return func(state string) map[string]any { return map[string]any{"id": "x1", field: state} }
}

type resentDeleteKind struct {
	name  string
	body  func(string) map[string]any
	set   map[string]tftypes.Value
	build func(*Meta) resource.Resource
}

// The provider's own DELETE, resent after a 504, must not come back as a
// failed destroy. Every kind whose delete the platform can refuse while it's
// `deleting` reads the resource on a 409 and waits the delete out. The
// security group and the file store answer a repeated DELETE with 204 by
// their contract, and are held to both answers.
func TestADeleteResentAfterA504IsWaitedOut(t *testing.T) {
	kinds := []resentDeleteKind{
		{"instance group", func(s string) map[string]any {
			return map[string]any{"id": "x1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": s}
		}, nil, func(m *Meta) resource.Resource {
			return withMeta(&instanceGroupResource{}, m)
		}},
		{"VPC peering", stateBody("state"), map[string]tftypes.Value{"vpc": str("v1")},
			func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) }},
		{"subnet", stateBody("state"), map[string]tftypes.Value{"network": str("n1")},
			func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) }},
		{"network", func(s string) map[string]any {
			return map[string]any{"id": "x1", "type": "evpn", "state": s, "evpn": map[string]any{"type": "l3vpn"}}
		}, nil, func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) }},
		{"security group", stateBody("state"), nil,
			func(m *Meta) resource.Resource {
				return withMeta(&securityGroupResource{}, m)
			}},
		{"file store", stateBody("state"), nil,
			func(m *Meta) resource.Resource { return withMeta(&fileStoreResource{}, m) }},
		{"project", stateBody("status"), map[string]tftypes.Value{"organization_id": str("org-1"), "region": str("test")},
			func(m *Meta) resource.Resource { return withMeta(&projectResource{}, m) }},
	}
	for _, k := range kinds {
		for _, refusal := range []int{http.StatusConflict, http.StatusNoContent} {
			t.Run(fmt.Sprintf("%s answers %d", k.name, refusal), func(t *testing.T) {
				checkResentDelete(t, k, refusal)
			})
		}
	}
}

func checkResentDelete(t *testing.T, kind resentDeleteKind, refusal int) {
	t.Helper()
	api := &resentDeleteAPI{body: kind.body, refusal: refusal, state: "active", staleReadback: true}
	handler := api.handler(t)
	rt := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		return reply.Result(), nil
	}))
	r := kind.build(resendMetaWithTransport(t, "https://example.test", rt))
	set := map[string]tftypes.Value{"id": str("x1")}
	for name, v := range kind.set {
		set[name] = v
	}
	raw, s := testValue(t, r, set)
	state := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), heldDelete(t, state, identityHeld), &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy failed: %s", diagText(resp.Diagnostics))
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	if len(api.deleteIDs) != 2 || api.deleteIDs[0] == "" || api.deleteIDs[0] != api.deleteIDs[1] {
		t.Errorf("DELETE request IDs = %q, want the same ID on the first send and resend", api.deleteIDs)
	}
	if api.state != "" {
		t.Errorf("the destroy returned while the resource was still %q", api.state)
	}
}

// Receipt and UID confirmation runs even for explicit IDs. A GET that sees
// deletion under way after a 504 starts waiting. A GET that still sees the
// object active permits a resend, whose answer also leads to a wait for 404.
func TestReceiptProtectedDeleteWaitsAfterA504(t *testing.T) {
	const uid = "00000000-0000-4000-8000-00000000000a"
	for _, kind := range []struct {
		name  string
		build func(*Meta) resource.Resource
	}{
		{"network", func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) }},
		{"security group", func(m *Meta) resource.Resource {
			return withMeta(&securityGroupResource{}, m)
		}},
	} {
		for _, tc := range []struct {
			name          string
			staleReadback bool
			visibleAtGate bool
			want          []string
		}{
			{"deleting is visible", false, false, []string{"GET active", "GET active", "DELETE 504", "GET deleting", "GET 404"}},
			{"deleting at the gate", true, true, []string{"GET active", "GET active", "DELETE 504", "GET active", "GET deleting", "GET 404"}},
			{"active is still visible", true, false, []string{"GET active", "GET active", "DELETE 504", "GET active", "GET active", "DELETE 204", "GET deleting", "GET 404"}},
		} {
			t.Run(kind.name+"/"+tc.name, func(t *testing.T) {
				api := &resentDeleteAPI{
					body:    heldBody(kind.name == "network", uid),
					refusal: http.StatusNoContent, state: "active", staleReadback: tc.staleReadback, visibleAtGate: tc.visibleAtGate,
				}
				got := deleteHeld(t, kind.build(resendingMeta(t, api.serve(t).URL)), api, uid)
				t.Logf("requests: %v", got)
				if !slices.Equal(got, tc.want) {
					t.Errorf("requests = %v, want %v", got, tc.want)
				}
			})
		}
	}
}

func heldBody(network bool, uid string) func(string) map[string]any {
	return func(state string) map[string]any {
		body := map[string]any{"id": "x1", "uid": uid, "state": state}
		if network {
			body["type"], body["evpn"] = "evpn", map[string]any{"type": "l3vpn"}
		}
		return body
	}
}

func deleteHeld(t *testing.T, r resource.Resource, api *resentDeleteAPI, uid string) []string {
	t.Helper()
	raw, schema := testValue(t, r, map[string]tftypes.Value{"id": str("x1")})
	state := tfsdk.State{Raw: raw, Schema: schema.Schema}
	resp := resource.DeleteResponse{State: state}
	freshPrivate(t, &resp.Private, nil)
	if ds := recordUID(t.Context(), resp.Private, uid); ds.HasError() {
		t.Fatal(ds)
	}
	r.Delete(t.Context(), resource.DeleteRequest{State: state, Private: resp.Private}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %s", diagText(resp.Diagnostics))
	}
	api.mu.Lock()
	defer api.mu.Unlock()
	return slices.Clone(api.calls)
}

// A 409 on a resource that is neither `deleting` nor mid-operation is a real
// refusal, and is reported with the platform's own reason rather than waited
// on. An `active` group answers one, with CONFLICT_IN_USE, while its
// credentials can't be revoked yet.
func TestADeleteRefusedForAnotherReasonIsStillReported(t *testing.T) {
	api := &resentDeleteAPI{body: func(s string) map[string]any {
		return map[string]any{"id": "x1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": s}
	}, refusal: http.StatusConflict, state: "active"}
	api.deletes = 1 // the first DELETE is the refused one
	r := withMeta(&instanceGroupResource{}, resendingMeta(t, api.serve(t).URL))
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("x1")})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	r.Delete(context.Background(), heldDelete(t, st, identityHeld), &resp)

	if !resp.Diagnostics.HasError() {
		t.Fatal("a refused delete reported success")
	}
	detail := diagText(resp.Diagnostics)
	for _, want := range []string{"409", "CONFLICT_IN_USE", "req-409"} {
		if !strings.Contains(detail, want) {
			t.Errorf("the diagnostic doesn't carry %q: %s", want, detail)
		}
	}
	// Two before the DELETE, which finds no delete running, and the one that
	// told the refusal apart.
	if api.reads != 3 {
		t.Errorf("%d reads, want the two before the delete and the one that told the refusal apart", api.reads)
	}
}

func TestInterruptedClusterDeleteWithoutAnAnswerSaysHowToRetry(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	deletes, goneReads := 0, 0
	wire := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		reply := httptest.NewRecorder()
		if req.Method == http.MethodDelete {
			deletes++
			if deletes == 1 {
				cancel()
				return nil, req.Context().Err()
			}
			reply.WriteHeader(http.StatusNoContent)
		} else if deletes == 2 {
			goneReads++
			writeTestError(t, reply, http.StatusNotFound, "not found")
		} else {
			writeTestJSON(t, reply, http.StatusOK, map[string]any{"id": "x1", "uid": identityHeld, "state": settledState})
		}
		return reply.Result(), nil
	}))
	meta := resendMetaWithTransport(t, "https://example.test", wire)
	meta.Endpoint = "https://example.test"
	r := withMeta(&clusterResource{}, meta)
	raw, schema := testValue(t, r, map[string]tftypes.Value{"id": str("x1")})
	prior := tfsdk.State{Raw: raw, Schema: schema.Schema}
	req := heldDelete(t, prior, identityHeld)
	stopped := resource.DeleteResponse{State: prior}
	r.Delete(ctx, req, &stopped)
	if !stopped.Diagnostics.HasError() || stopped.State.Raw.IsNull() || deletes != 1 {
		t.Fatalf("stopped destroy sent %d deletes and left %v: %s", deletes, stopped.State.Raw, diagText(stopped.Diagnostics))
	}

	retried := resource.DeleteResponse{State: stopped.State}
	r.Delete(t.Context(), req, &retried)
	if retried.Diagnostics.HasError() || deletes != 2 || goneReads == 0 {
		t.Fatalf("retried destroy sent %d deletes and read absence %d times: %s", deletes, goneReads, diagText(retried.Diagnostics))
	}
	containsAll(t, "the interrupted destroy", diagText(stopped.Diagnostics), "didn't answer the delete request", "may still be deleting", "terraform destroy")
}

func TestFirstClusterDeleteCutOffKeepsLostAnswer(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes, afterCancel := 0, 0
	wire := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if ctx.Err() != nil {
			afterCancel++
		}
		if req.Method == http.MethodDelete {
			deletes++
			cancel()
			return nil, io.EOF
		}
		reply := httptest.NewRecorder()
		writeTestJSON(t, reply, http.StatusOK, map[string]any{"id": "x1", "uid": identityHeld, "state": settledState})
		return reply.Result(), nil
	}))
	meta := resendMetaWithTransport(t, "https://example.test", wire)
	meta.Endpoint = "https://example.test"
	r := withMeta(&clusterResource{}, meta)
	raw, schema := testValue(t, r, map[string]tftypes.Value{"id": str("x1")})
	prior := tfsdk.State{Raw: raw, Schema: schema.Schema}
	stopped := resource.DeleteResponse{State: prior}
	r.Delete(ctx, heldDelete(t, prior, identityHeld), &stopped)

	detail := diagText(stopped.Diagnostics)
	if !stopped.Diagnostics.HasError() || !stopped.State.Raw.Equal(prior.Raw) || deletes != 1 || afterCancel != 0 {
		t.Fatalf("stopped destroy sent %d DELETEs and %d requests after cancel, and left %v: %s",
			deletes, afterCancel, stopped.State.Raw, detail)
	}
	containsAll(t, "the unanswered DELETE", detail, "context canceled", "The platform didn't say whether it took the delete", "stays in state", "terraform destroy")
}

func TestClusterDeleteCutOffAfterRefusalKeepsBothAnswers(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes, afterCancel := 0, 0
	wire := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if ctx.Err() != nil {
			afterCancel++
		}
		reply := httptest.NewRecorder()
		if req.Method == http.MethodDelete {
			deletes++
			switch deletes {
			case 1:
				reply.WriteHeader(http.StatusBadGateway)
			case 2:
				writeTestJSON(t, reply, http.StatusConflict, map[string]any{"error": map[string]any{
					"code": http.StatusConflict, "message": "another operation was finishing", "requestId": "delete-refusal-id",
				}})
			case 3:
				cancel()
				return nil, io.EOF
			}
		} else {
			writeTestJSON(t, reply, http.StatusOK, map[string]any{"id": "x1", "uid": identityHeld, "state": settledState})
		}
		return reply.Result(), nil
	}))
	meta := resendMetaWithTransport(t, "https://example.test", wire)
	meta.Endpoint = "https://example.test"
	r := withMeta(&clusterResource{}, meta)
	raw, schema := testValue(t, r, map[string]tftypes.Value{"id": str("x1")})
	prior := tfsdk.State{Raw: raw, Schema: schema.Schema}
	stopped := resource.DeleteResponse{State: prior}
	r.Delete(ctx, heldDelete(t, prior, identityHeld), &stopped)

	detail := diagText(stopped.Diagnostics)
	t.Logf("DELETEs=%d requests after cancellation=%d diagnostic=%s", deletes, afterCancel, detail)
	if !stopped.Diagnostics.HasError() || !stopped.State.Raw.Equal(prior.Raw) || deletes != 3 || afterCancel != 0 {
		t.Fatalf("stopped destroy sent %d DELETEs and %d requests after cancel, and left %v: %s",
			deletes, afterCancel, stopped.State.Raw, detail)
	}
	containsAll(t, "the interrupted destroy", detail, "The platform didn't say whether it took the delete",
		"An earlier delete was refused", "delete-refusal-id", "terraform destroy")
}

func TestWebhookDeleteKeepsItsDiagnosticWhenCutOff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deletes, afterCancel := 0, 0
	wire := noWaitRetry(retryTransportFunc(func(req *http.Request) (*http.Response, error) {
		if ctx.Err() != nil {
			afterCancel++
		}
		if req.Method == http.MethodDelete {
			deletes++
			cancel()
			return nil, io.EOF
		}
		reply := httptest.NewRecorder()
		writeHeldSubscription(reply)
		return reply.Result(), nil
	}))
	meta := resendMetaWithTransport(t, "https://example.test", wire)
	meta.Endpoint = "https://example.test"
	r := withMeta(&webhookSubscriptionResource{}, meta)
	raw, schema := testValue(t, r, map[string]tftypes.Value{
		"id": str(testSubscriptionID), "url": str("https://hooks.example.test/x"),
	})
	prior := tfsdk.State{Raw: raw, Schema: schema.Schema}
	stopped := resource.DeleteResponse{State: prior}
	r.Delete(ctx, resource.DeleteRequest{State: prior}, &stopped)

	detail := diagText(stopped.Diagnostics)
	t.Logf("DELETEs=%d requests after cancellation=%d diagnostic=%s", deletes, afterCancel, detail)
	if !stopped.Diagnostics.HasError() || !stopped.State.Raw.Equal(prior.Raw) || deletes != 1 || afterCancel != 0 {
		t.Fatalf("stopped destroy sent %d DELETEs and %d requests after cancel, and left %v: %s",
			deletes, afterCancel, stopped.State.Raw, detail)
	}
	if strings.Contains(detail, "didn't say whether it took the delete") {
		t.Errorf("webhook got the cluster cutoff diagnostic: %s", detail)
	}
	containsAll(t, "the interrupted webhook delete", detail, "context canceled")
}
