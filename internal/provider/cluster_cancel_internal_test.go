package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

// cancelAPI is one cluster that follows the contract's delete and cancel
// admission: delete only from `active` or `failed`, cancel only from
// `creating` or `updating`.
type cancelAPI struct {
	mu    sync.Mutex
	state string // "" once the cluster is gone
	// cancelStatus, when set, is how cancel answers instead of settling.
	cancelStatus int
	// settleOnCancel is the state the cluster has reached on its own by the
	// time a refused cancel arrives.
	settleOnCancel string
	// deleteStatus, when set, is the success status returned by delete.
	deleteStatus int
	calls        []string

	// execution is the id of the operation in flight, as a read of the
	// cluster names it in `operation.executionId`. Empty reads as "e1".
	execution string
	// noExecution leaves `operation` out of every read.
	noExecution bool
	// moves is how many cancels find that the cluster has begun another
	// operation since it was read: each one moves execution on first.
	moves int
	// sent is the executionId each cancel named.
	sent []string

	// onBusy is the cluster's `on_destroy_busy` in state, or "" for unset.
	onBusy string
	// settlesAfter is how many reads a `creating` or `updating` cluster takes
	// to settle `active` on its own. Zero never does, short of a cancel.
	settlesAfter int
	busyReads    int
	// restarts is how many deletes find that another operation began on the
	// settled cluster just before them, as another run's apply would.
	restarts int
	// opStatus, when set, is the `operation.status` a read reports. Left
	// empty, it follows the state: `succeeded` once active, `failed` once
	// failed, and `running` while busy. A cancel sets it to `cancelled`.
	opStatus string
	// afterCancel is the state an accepted cancel leaves, `failed` when
	// empty, as the contract settles it. "gone" leaves no cluster at all.
	afterCancel string
	cancelDelay time.Duration
	// onRefused, when set, runs each time a request is refused as busy.
	onRefused func()

	// uid is the cluster's uid as a read names it, none when empty.
	uid string
	// held is the uid the row holds, none when empty.
	held string
	// replacedOnRead is the read on which the cluster is found to be another,
	// counting from 1: the row's cluster was deleted and another tool made
	// a new one under the id, with uid newcomer, `creating` and settling
	// `active` two reads later. Zero never.
	replacedOnRead int
	// goneAfterRead makes that numbered read answer 404.
	goneAfterRead int
	reads         int
	// readsFail answers every read 500.
	readsFail bool
}

// newcomer is the uid of the cluster another tool makes under the id.
const newcomer = "00000000-0000-4000-8000-0000000000bb"

func (a *cancelAPI) status() string {
	if a.opStatus != "" {
		return a.opStatus
	}
	switch a.state {
	case "active":
		return "succeeded"
	case "failed":
		return "failed"
	}
	return "running"
}

func (a *cancelAPI) running() string {
	if a.execution == "" {
		a.execution = "e1"
	}
	return a.execution
}

func (a *cancelAPI) refuse(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"code":%d,"message":%q,"requestId":"req-cancel-1"}}`, status, msg)
}

func (a *cancelAPI) handler(t *testing.T) http.Handler {
	t.Helper()
	const clusterPath = "/v1/regions/{r}/projects/{p}/compute/clusters/{id}"
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+clusterPath, func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.reads++; a.reads == a.replacedOnRead {
			a.state, a.uid, a.execution, a.opStatus, a.busyReads, a.settlesAfter = "creating", newcomer, "theirs", "", 0, 2
		}
		if a.goneAfterRead == a.reads {
			a.state = ""
		}
		if a.readsFail {
			writeTestError(t, w, http.StatusInternalServerError, "unavailable")
			return
		}
		switch a.state {
		case "":
			writeTestError(t, w, http.StatusNotFound, "not found")
			return
		case "deleting":
			a.state = "" // gone on the next read
			body := map[string]any{"id": "c1", "state": "deleting"}
			if a.uid != "" {
				body["uid"] = a.uid
			}
			writeJSON(w, body)
			return
		}
		if (a.state == "creating" || a.state == "updating") && a.settlesAfter > 0 {
			a.busyReads++
			if a.busyReads >= a.settlesAfter {
				a.state, a.busyReads = "active", 0
			}
		}
		body := map[string]any{"id": "c1", "state": a.state}
		if a.onRefused != nil {
			body["clusterType"] = verRef(1)
			body["nodePools"] = []any{map[string]any{"id": "workers", "nodeCount": 2}}
		}
		if a.uid != "" {
			body["uid"] = a.uid
		}
		if !a.noExecution {
			body["operation"] = map[string]any{"executionId": a.running(), "status": a.status()}
		}
		writeJSON(w, body)
	})
	mux.HandleFunc("DELETE "+clusterPath, func(w http.ResponseWriter, _ *http.Request) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.calls = append(a.calls, "delete")
		if a.state == "active" && a.restarts > 0 {
			a.restarts--
			a.state = "updating"
			a.execution = fmt.Sprintf("e%d", len(a.calls)+1)
		}
		switch a.state {
		case "":
			writeTestError(t, w, http.StatusNotFound, "not found")
		case "active", "failed":
			a.state = "deleting"
			status := a.deleteStatus
			if status == 0 {
				status = http.StatusNoContent
			}
			w.WriteHeader(status)
		default:
			a.refuse(w, http.StatusConflict, "cluster is "+a.state+"; cancel it first (POST .../cancel)")
		}
	})
	mux.HandleFunc("POST "+clusterPath+"/cancel", func(w http.ResponseWriter, r *http.Request) {
		if a.cancelDelay > 0 {
			select {
			case <-time.After(a.cancelDelay):
			case <-r.Context().Done():
			}
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		a.calls = append(a.calls, "cancel")
		var req struct {
			ExecutionID string `json:"executionId"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ExecutionID == "" {
			a.refuse(w, http.StatusBadRequest, "executionId is required")
			return
		}
		a.sent = append(a.sent, req.ExecutionID)
		if a.moves > 0 {
			a.moves--
			a.execution = fmt.Sprintf("e%d", len(a.sent)+1)
		}
		if a.settleOnCancel == "" && req.ExecutionID != a.running() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprintf(w, `{"error":{"code":409,"message":"executionId %s is not the operation in flight","requestId":"req-cancel-1",`+
				`"details":[{"reason":"CONFLICT_VERSION"}]}}`, req.ExecutionID)
			return
		}
		if a.settleOnCancel != "" {
			a.state = a.settleOnCancel
		}
		if a.cancelStatus != 0 {
			a.refuse(w, a.cancelStatus, "cancel refused while "+a.state)
			return
		}
		if a.state != "creating" && a.state != "updating" {
			a.refuse(w, http.StatusConflict, "cluster is "+a.state+"; nothing is in flight")
			return
		}
		a.state, a.opStatus = "failed", "cancelled"
		switch a.afterCancel {
		case "":
		case "gone":
			a.state = ""
		default:
			a.state = a.afterCancel
		}
		writeJSON(w, map[string]any{
			"id": "c1", "state": "failed", "stateReason": "CANCELLED",
			"operation": map[string]any{"executionId": req.ExecutionID, "status": "cancelled"},
		})
	})
	// The waits follow the event log. This fake has none, which stops them
	// following it.
	mux.HandleFunc("GET /v1/regions/test/projects/test/compute/clusters/c1/runtime/events", http.NotFound)
	// A refresh asks for the SSH users. A landscape without the route keeps
	// what state holds.
	mux.HandleFunc("GET /v1/regions/test/projects/test/compute/clusters/c1/ssh-access", http.NotFound)
	mux.HandleFunc("GET /v1/regions/test/projects/test/networking/vpcs", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, map[string]any{"items": []any{}}) })
	// Anything else, including an update, is answered as busy.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.calls = append(a.calls, r.Method+" "+r.URL.Path)
		onRefused := a.onRefused
		if r.Method != http.MethodPatch {
			onRefused = nil
		}
		if onRefused != nil {
			a.state = "updating"
		} // Busy race after admission.
		a.mu.Unlock()
		if onRefused != nil {
			onRefused()
		}
		a.refuse(w, http.StatusConflict, "the cluster is busy")
	})
	return mux
}

func (a *cancelAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(a.handler(t))
	t.Cleanup(server.Close)
	return server
}

func (a *cancelAPI) destroy(t *testing.T) resource.DeleteResponse {
	t.Helper()
	server := a.serve(t)
	return a.destroyWithMeta(t, testClusterMeta(t, server.URL, time.Minute))
}

func (a *cancelAPI) destroyWithMeta(t *testing.T, meta *Meta) resource.DeleteResponse {
	t.Helper()
	r := withMeta(&clusterResource{}, meta)
	if a.uid == "" && a.held == "" {
		a.uid, a.held = identityHeld, identityHeld
	}
	values := clusterValues(verRef(1), verRef(1), 2, "creating")
	delete(values, "uid") // The fixture supplies its own private UID, including absence.
	if a.onBusy != "" {
		values[onDestroyBusyAttribute] = str(a.onBusy)
	}
	raw, s := testValue(t, r, values)
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	req := resource.DeleteRequest{State: st}
	freshPrivate(t, &req.Private, nil)
	if d := recordUID(context.Background(), req.Private, a.held); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.DeleteResponse{State: st}
	r.Delete(context.Background(), req, &resp)
	return resp
}

func (a *cancelAPI) callList() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return strings.Join(a.calls, " ")
}

// A cluster still creating, typically tainted after its create wait timed out,
// is destroyed by cancelling the create first, and the user is told.
func TestDestroyCancelsAnOperationInFlight(t *testing.T) {
	for _, from := range []string{"creating", "updating"} {
		t.Run(from, func(t *testing.T) {
			api := &cancelAPI{state: from}
			resp := api.destroy(t)
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
			}
			if got := api.callList(); got != "delete cancel delete" {
				t.Errorf("calls = %q", got)
			}
			if api.state != "" {
				t.Errorf("the cluster is still %s", api.state)
			}
			if !hasWarning(resp.Diagnostics, "cancelled") || !hasWarning(resp.Diagnostics, from) {
				t.Errorf("no warning naming the cancelled %s operation: %v", from, resp.Diagnostics)
			}
		})
	}
}

// The contract pins a cancel to one operation: the body names the execution
// id a read of the cluster gave just before, so a cancel acting on a stale
// view can't stop an operation it never saw.
func TestDestroyCancelsTheOperationItRead(t *testing.T) {
	api := &cancelAPI{state: "updating", execution: "op-7"}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if len(api.sent) != 1 || api.sent[0] != "op-7" {
		t.Errorf("cancels named %q, want one naming op-7", api.sent)
	}
}

// The cluster began another operation between the read and the cancel, so the
// platform refuses the stale id. The destroy reads the cluster again and
// cancels the operation now running, once.
func TestDestroyCancelsAgainWhenTheOperationMovedOn(t *testing.T) {
	api := &cancelAPI{state: "updating", moves: 1}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if got := strings.Join(api.sent, " "); got != "e1 e2" {
		t.Errorf("cancels named %q, want e1 then e2", got)
	}
	if got := api.callList(); got != "delete cancel cancel delete" {
		t.Errorf("calls = %q", got)
	}
	if api.state != "" {
		t.Errorf("the cluster is still %s", api.state)
	}
}

// An operation that moves on again is not chased: the destroy stops with the
// platform's answer and both ids, and the cluster stays in state.
func TestDestroyStopsWhenTheOperationKeepsMovingOn(t *testing.T) {
	api := &cancelAPI{state: "updating", moves: 2}
	resp := api.destroy(t)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a cancel refused twice reported success")
	}
	if got := strings.Join(api.sent, " "); got != "e1 e2" {
		t.Errorf("cancels named %q, want e1 then e2 and no third", got)
	}
	e := resp.Diagnostics.Errors()[0]
	text := e.Summary() + "\n" + e.Detail()
	for _, want := range []string{"409", "e2", "another operation", "Nothing was deleted"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic does not say %q:\n%s", want, text)
		}
	}
	if resp.State.Raw.IsNull() {
		t.Error("the cluster was dropped from state")
	}
}

// A cluster mid-operation that names no operation leaves nothing to cancel. No
// cancel is sent without an id, which the platform would refuse with a 400.
func TestDestroyNamesAMissingOperationRatherThanSendingNoID(t *testing.T) {
	api := &cancelAPI{state: "creating", noExecution: true}
	resp := api.destroy(t)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a cluster with no operation id reported success")
	}
	if got := api.callList(); got != "delete" {
		t.Errorf("calls = %q, want the delete and no cancel", got)
	}
	e := resp.Diagnostics.Errors()[0]
	text := e.Summary() + "\n" + e.Detail()
	for _, want := range []string{"operation.executionId", "creating", "the destroy can be run again"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic does not say %q:\n%s", want, text)
		}
	}
}

// A destroy of a cluster already being deleted, such as one an earlier
// destroy stopped waiting for, waits for that delete. It sends no second
// DELETE, which the platform would answer 409, and cancels nothing.
func TestDestroyWaitsOutADeleteAlreadyRunning(t *testing.T) {
	api := &cancelAPI{state: "deleting"}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if got := api.callList(); got != "" {
		t.Errorf("calls = %q, want no delete and no cancel", got)
	}
	if len(resp.Diagnostics.Warnings()) != 0 {
		t.Errorf("warned about a cancel that never happened: %v", resp.Diagnostics)
	}
}

// Any success answer means the platform took the delete. The destroy waits
// for the cluster to disappear just as it does for the contract's 204.
func TestDestroyWaitsAfterAnySuccessfulDeleteAnswer(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent, 299} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			api := &cancelAPI{state: "active", deleteStatus: status}
			resp := api.destroy(t)
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy after delete answered %d: %v", status, resp.Diagnostics.Errors())
			}
			if got := api.callList(); got != "delete" {
				t.Errorf("calls = %q, want one delete", got)
			}
			if api.state != "" {
				t.Errorf("the cluster is still %s, so the delete was not waited out", api.state)
			}
		})
	}
}

// The operation finished on its own between the refused delete and the
// cancel. Nothing was cancelled, so the delete is simply asked again.
func TestDestroyRetriesWhenTheOperationSettlesFirst(t *testing.T) {
	api := &cancelAPI{state: "creating", settleOnCancel: "active"}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if got := api.callList(); got != "delete cancel delete" {
		t.Errorf("calls = %q", got)
	}
	if len(resp.Diagnostics.Warnings()) != 0 {
		t.Errorf("warned about a cancel the platform refused: %v", resp.Diagnostics)
	}
}

// Another delete started between the refused delete and the cancel. The cancel
// is refused because nothing is in flight, and the destroy waits for that
// delete instead of failing.
func TestDestroyWaitsWhenADeleteStartsBeforeTheCancel(t *testing.T) {
	api := &cancelAPI{state: "creating", settleOnCancel: "deleting"}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if api.state != "" {
		t.Errorf("the cluster is still %s", api.state)
	}
	if len(resp.Diagnostics.Warnings()) != 0 {
		t.Errorf("warned about a cancel the platform refused: %v", resp.Diagnostics)
	}
}

// A refused cancel stops the destroy with the platform's own answer, and the
// cluster stays in state so a later destroy can try again.
func TestDestroyStopsWhenTheCancelIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   string
	}{
		{"not cancellable", http.StatusConflict, "409"},
		{"engine unreachable", http.StatusGatewayTimeout, "504"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &cancelAPI{state: "creating", cancelStatus: tc.status}
			resp := api.destroy(t)
			if !resp.Diagnostics.HasError() {
				t.Fatal("a refused cancel reported success")
			}
			e := resp.Diagnostics.Errors()[0]
			text := e.Summary() + "\n" + e.Detail()
			for _, want := range []string{"cancel", tc.want, "req-cancel-1", "creating", "Nothing was deleted"} {
				if !strings.Contains(text, want) {
					t.Errorf("diagnostic does not say %q:\n%s", want, text)
				}
			}
			if got := api.callList(); got != "delete cancel" {
				t.Errorf("calls = %q", got)
			}
			if resp.State.Raw.IsNull() {
				t.Error("the cluster was dropped from state")
			}
		})
	}
}

// Cancelling is a destroy's decision and nothing else's. A refresh, a plan and
// an update all meet a cluster mid-operation and must leave it running.
func TestOnlyADestroyCancels(t *testing.T) {
	// Use an ordinary busy update. A creating row resumes before any PATCH.
	// The update's deadline passes once the platform has refused it as busy,
	// not after 50ms, which a loaded machine could spend before the update
	// was even sent. Then the test would pass without reaching the busy path.
	ctx := newTestDeadline(t)
	api := &cancelAPI{state: "active", uid: identityHeld, onRefused: ctx.expire}
	server := api.serve(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Hour))
	stateRaw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "updating"))
	st := tfsdk.State{Raw: stateRaw, Schema: s.Schema}

	var read resource.ReadResponse
	read.State = st
	r.Read(context.Background(), resource.ReadRequest{State: st}, &read)

	changed := clusterValues(verRef(1), verRef(1), 3, "")
	changed["display_name"] = tftypes.NewValue(tftypes.String, "renamed")
	planRaw, _ := testValue(t, r, changed)
	plan := tfsdk.Plan{Raw: planRaw, Schema: s.Schema}
	planResp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema}, Plan: plan, State: st,
	}, &planResp)

	update := resource.UpdateResponse{State: st}
	r.Update(ctx, resource.UpdateRequest{State: st, Plan: plan}, &update)

	got := api.callList()
	if strings.Contains(got, "cancel") {
		t.Errorf("a non-destroy path cancelled the operation: %q", got)
	}
	if !strings.Contains(got, "PATCH") {
		t.Errorf("calls = %q, want the update sent and refused as busy", got)
	}
	if api.state != "updating" {
		t.Errorf("the cluster is %s, want it still updating", api.state)
	}
}

// A create whose wait times out leaves the operation running and says so:
// where it had got to, that Terraform taints it, and the untaint and apply
// that wait for it instead of replacing it.
func TestATimedOutWaitSaysTheOperationKeepsRunning(t *testing.T) {
	// The deadline passes on the second read of a still-creating cluster,
	// not on the clock. A 20ms operation timeout also bounded the POST, and
	// a loaded machine spent it there, so the create failed for want of an
	// answer and never reached the wait this test is about.
	ctx := newTestDeadline(t)
	var reads atomic.Int32
	var tags map[string]string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			t.Error("a timed-out create was cancelled")
		}
		if r.Method == http.MethodPost {
			var body struct {
				Tags map[string]string `json:"tags"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create: %v", err)
			}
			tags = body.Tags
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = fmt.Fprintf(w, `{"id":"c1","uid":%q,"state":"creating"}`, identityHeld)
			return
		}
		if tags == nil {
			writeTestError(t, w, http.StatusNotFound, "not created yet")
			return
		}
		if reads.Add(1) == 2 {
			ctx.expire()
		}
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": "creating", "tags": tags})
	}))
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Hour))
	planRaw, s := testValue(t, r, clusterValues(verRef(1), "", 2, ""))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("a create that never settled reported success")
	}
	e := resp.Diagnostics.Errors()[0]
	text := e.Summary() + "\n" + e.Detail()
	for _, want := range []string{"still being created", "still `creating`", "still be running",
		"tainted", "terraform untaint '<address>'\n    terraform apply", "`timeouts`"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic does not say %q:\n%s", want, text)
		}
	}
	if got := stateAttr(t, resp.State, "id"); got != "c1" {
		t.Errorf("id in state = %q", got)
	}
}

// Only a timeout means the operation is still running. A wait that ended on a
// `failed` cluster must not tell the user a destroy has anything to cancel.
func TestOnlyATimeoutSaysTheOperationKeepsRunning(t *testing.T) {
	timedOut := fmt.Errorf("%w: the cluster to finish scaling did not settle", errWaitTimeout)
	failed := fmt.Errorf("the platform reports the cluster as failed")
	for _, tc := range []struct {
		err  error
		want bool
	}{{timedOut, true}, {failed, false}} {
		var diags diag.Diagnostics
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, tc.err)
		detail := diags.Errors()[0].Detail()
		if got := strings.Contains(detail, "terraform destroy` cancels"); got != tc.want {
			t.Errorf("%v: advice present = %v, want %v:\n%s", tc.err, got, tc.want, detail)
		}
	}
}

// planDestroyOf plans the destroy of a cluster that read prior at refresh, or
// its replacement when replace is set.
func planDestroyOf(t *testing.T, prior string, replace bool) resource.ModifyPlanResponse {
	t.Helper()
	r := withMeta(&clusterResource{}, testClusterMeta(t, "https://unused.invalid", time.Minute))
	stateRaw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, prior))
	st := tfsdk.State{Raw: stateRaw, Schema: s.Schema}
	planRaw := tftypes.NewValue(stateRaw.Type(), nil)
	config := tfsdk.Config{Raw: planRaw, Schema: s.Schema}
	if replace {
		values := clusterValues(verRef(1), verRef(1), 2, prior)
		values["project"] = str("elsewhere")
		values["allow_replace"] = tftypes.NewValue(tftypes.Bool, true)
		planRaw, _ = testValue(t, r, values)
		config = tfsdk.Config{Raw: planRaw, Schema: s.Schema}
	}
	plan := tfsdk.Plan{Raw: planRaw, Schema: s.Schema}
	resp := resource.ModifyPlanResponse{Plan: plan}
	if replace {
		resp.RequiresReplace = path.Paths{path.Root("project")}
	}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{Config: config, Plan: plan, State: st}, &resp)
	return resp
}

// A destroy cancels whatever the cluster is running, and an upgrade cut off
// that way can't be resumed. The apply says so once it happens, but the
// approval comes first, so the plan says it too, when state shows an
// operation in flight.
func TestPlanningTheDestroyOfABusyClusterSaysItCancels(t *testing.T) {
	for _, tc := range []struct {
		prior   string
		replace bool
		warns   bool
	}{
		{"updating", false, true},
		{"creating", false, true},
		{"updating", true, true},
		{"active", false, false},
		{"failed", false, false},
		{"active", true, false},
	} {
		resp := planDestroyOf(t, tc.prior, tc.replace)
		if resp.Diagnostics.HasError() {
			t.Fatalf("%s: plan: %v", tc.prior, resp.Diagnostics.Errors())
		}
		if got := hasWarning(resp.Diagnostics, "cancel"); got != tc.warns {
			t.Errorf("%s, replace=%v: warned = %v, want %v: %v", tc.prior, tc.replace, got, tc.warns, resp.Diagnostics)
		}
	}
}

// With `on_destroy_busy = "wait"`, a destroy that meets a cluster mid-operation
// waits for the operation to finish and then deletes the cluster. Nothing is
// cancelled, so nothing is warned about.
func TestDestroyWaitsForTheOperationWhenAsked(t *testing.T) {
	for _, from := range []string{"creating", "updating"} {
		t.Run(from, func(t *testing.T) {
			api := &cancelAPI{state: from, onBusy: destroyWaits, settlesAfter: 3}
			resp := api.destroy(t)
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
			}
			if got := api.callList(); got != "delete delete" {
				t.Errorf("calls = %q, want a refused delete, then the delete once the operation finished", got)
			}
			if api.state != "" {
				t.Errorf("the cluster is still %s", api.state)
			}
			if len(resp.Diagnostics.Warnings()) != 0 {
				t.Errorf("warned about a cancel that never happened: %v", resp.Diagnostics)
			}
		})
	}
}

// `cancel`, written out, is what an unset `on_destroy_busy` already does.
func TestDestroyCancelsWhenToldToCancel(t *testing.T) {
	api := &cancelAPI{state: "updating", onBusy: destroyCancels, settlesAfter: 5}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if got := api.callList(); got != "delete cancel delete" {
		t.Errorf("calls = %q", got)
	}
}

// Another run's apply can start an operation on the cluster between its
// settling and the delete. A destroy that waits waits again, for as long as the
// delete timeout allows, rather than giving up after the three refusals a
// cancelling destroy allows itself.
func TestDestroyThatWaitsWaitsOutEachNewOperation(t *testing.T) {
	api := &cancelAPI{state: "updating", onBusy: destroyWaits, settlesAfter: 3, restarts: 3}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
	}
	if got := api.callList(); got != "delete delete delete delete delete" {
		t.Errorf("calls = %q, want four refused deletes and the one that landed", got)
	}
	if api.state != "" {
		t.Errorf("the cluster is still %s", api.state)
	}
}

// An operation that outlasts the delete timeout is reported, with what the
// destroy didn't do and the ways on. The cluster stays in state, untouched.
func TestDestroyThatWaitsReportsAnOperationThatOutlastsIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := &cancelAPI{state: "updating", onBusy: destroyWaits}
		handler := api.handler(t)
		client, err := k0rdent.NewClientWithResponses("http://test.invalid", k0rdent.WithHTTPClient(doerFunc(func(req *http.Request) (*http.Response, error) {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)
			return recorder.Result(), nil
		})))
		if err != nil {
			t.Fatal(err)
		}
		meta := &Meta{Client: client, Region: "test", Project: "test",
			Wait: waitConfig{Timeout: 50 * time.Millisecond, Interval: 10 * time.Millisecond}}
		resp := api.destroyWithMeta(t, meta)
		if !resp.Diagnostics.HasError() {
			t.Fatal("a destroy whose wait ran out reported success")
		}
		if got := api.callList(); got != "delete" {
			t.Errorf("calls = %q, want the refused delete and no cancel", got)
		}
		e := resp.Diagnostics.Errors()[0]
		text := e.Summary() + "\n" + e.Detail()
		for _, want := range []string{"on_destroy_busy", "updating", "Nothing was deleted", "timeouts.delete"} {
			if !strings.Contains(text, want) {
				t.Errorf("diagnostic does not say %q:\n%s", want, text)
			}
		}
		if api.state != "updating" {
			t.Errorf("the cluster is %s, want it still updating", api.state)
		}
		if resp.State.Raw.IsNull() {
			t.Error("the cluster was dropped from state")
		}
	})
}

// The plan warns before an approval that the destroy will cancel, and only
// when it will. One that waits says so instead, so the approval knows the
// destroy can take as long as the operation does.
func TestPlanWarnsAboutTheDestroyItWillDo(t *testing.T) {
	for _, tc := range []struct {
		onBusy, want, not string
	}{
		{"", "will cancel", "will wait"},
		{destroyCancels, "will cancel", "will wait"},
		{destroyWaits, "will wait", "will cancel"},
	} {
		t.Run("on_destroy_busy="+tc.onBusy, func(t *testing.T) {
			r := &clusterResource{}
			values := clusterValues(verRef(1), verRef(1), 2, "updating")
			if tc.onBusy != "" {
				values[onDestroyBusyAttribute] = str(tc.onBusy)
			}
			raw, s := testValue(t, r, values)
			var diags diag.Diagnostics
			warnOnBusyDestroy(context.Background(), tfsdk.State{Raw: raw, Schema: s.Schema}, createRecord{}, &diags)
			if !hasWarning(diags, tc.want) || hasWarning(diags, tc.not) {
				t.Errorf("warnings = %v, want one that says %q", diags.Warnings(), tc.want)
			}
		})
	}
}

func TestBusyDestroyWarningExplainsStateTiming(t *testing.T) {
	r := &clusterResource{}
	raw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "updating"))
	var diags diag.Diagnostics
	warnOnBusyDestroy(context.Background(), tfsdk.State{Raw: raw, Schema: s.Schema}, createRecord{}, &diags)

	const retry = "If the destroy then fails, running it again deletes the `failed` cluster."
	const stateTiming = "To let the operation finish, wait until the cluster reads `active` and plan again, or set `on_destroy_busy = \"wait\"` and apply it " +
		"before destroying. That apply sends nothing and doesn't wait."
	text := diagText(diags)
	for _, want := range []string{retry, stateTiming} {
		if !strings.Contains(text, want) {
			t.Errorf("warning doesn't cover cancel and wait recovery; want %q in:\n%s", want, text)
		}
	}
}

// A create whose wait times out records `on_destroy_busy` for a later destroy.
func TestATimedOutCreateKeepsTheDestroySettings(t *testing.T) {
	// Only the second poll expires the deadline. Both reads confirm the UID
	// from the POST, even if the second answer arrives before cancellation.
	ctx := newTestDeadline(t)
	var reads atomic.Int32
	mux := http.NewServeMux()
	const clusters = "/v1/regions/test/projects/test/compute/clusters"
	var tags map[string]any
	mux.HandleFunc("POST "+clusters, func(w http.ResponseWriter, req *http.Request) {
		tags = postedTags(t, req)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": "creating", "tags": tags})
	})
	mux.HandleFunc("GET "+clusters+"/c1", func(w http.ResponseWriter, _ *http.Request) {
		if tags == nil {
			writeTestError(t, w, http.StatusNotFound, "not created yet")
			return
		}
		if reads.Add(1) == 2 {
			ctx.expire()
		}
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": "creating", "tags": tags})
	})
	server := resettingServer(t, mux)
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Hour))
	values := clusterValues(verRef(1), "", 2, "")
	values[onDestroyBusyAttribute] = str(destroyWaits)
	planRaw, s := testValue(t, r, values)
	nullRaw := tftypes.NewValue(planRaw.Type(), nil)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: nullRaw, Schema: s.Schema}}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
	if got := diagText(resp.Diagnostics.Errors()); !strings.Contains(got, errWaitTimeout.Error()) {
		t.Errorf("expected a create timeout, got diagnostics:\n%s", diagText(resp.Diagnostics))
	}
	if got := stateAttr(t, resp.State, "id"); got != "c1" {
		t.Errorf("id in state = %q, want the answered create's id", got)
	}
	if got := stateAttr(t, resp.State, onDestroyBusyAttribute); got != destroyWaits {
		t.Errorf("on_destroy_busy in state = %q, want %q", got, destroyWaits)
	}
}

// A configured id isn't enough to record a create whose answer never arrived:
// it may name a cluster this state has never managed. The provider reads the id
// once more, and the cluster there doesn't show that this create made it.
func TestATimeoutBeforeTheCreateAnswerRecordsNothing(t *testing.T) {
	ctx := newTestDeadline(t)
	release := make(chan struct{})
	defer close(release)
	var posted atomic.Bool
	server := resettingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && !posted.Load() {
			writeTestError(t, w, http.StatusNotFound, "not created yet")
			return
		}
		if r.Method != http.MethodPost {
			if r.Method != http.MethodGet {
				t.Errorf("request after the unanswered POST: %s %s", r.Method, r.URL.Path)
			}
			writeJSON(w, map[string]any{"id": "c1", "uid": "11111111-2222-4333-8444-555555555555", "state": "creating"})
			return
		}
		posted.Store(true)
		ctx.expire()
		<-release
	}))
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Hour))
	planRaw, s := testValue(t, r, clusterValues(verRef(1), "", 2, ""))
	nullRaw := tftypes.NewValue(planRaw.Type(), nil)
	resp := resource.CreateResponse{State: tfsdk.State{Raw: nullRaw, Schema: s.Schema}}
	r.Create(ctx, resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("an unanswered create reported success")
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("id in state = %q, want nothing recorded", stateAttr(t, resp.State, "id"))
	}
	text := diagText(resp.Diagnostics)
	for _, want := range []string{"lost its answer", "adopt_uid", "11111111-2222-4333-8444-555555555555"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic does not say %q:\n%s", want, text)
		}
	}
}

// The way out of a destroy that waits, or into one, is to change
// `on_destroy_busy` and apply. On a cluster that is still `updating` that
// apply sends nothing and waits for nothing: the platform holds none of what
// changed, so it records the plan's value and returns. Otherwise it would sit
// out the very operation the change was made to stop waiting for.
func TestChangingOnlyProviderSettingsOnABusyClusterSendsNothing(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		writeJSON(w, map[string]any{"id": "c1", "state": "updating"})
	}))
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, 200*time.Millisecond))
	stateValues := clusterValues(verRef(1), verRef(1), 2, "updating")
	stateValues[onDestroyBusyAttribute] = str(destroyWaits)
	stateRaw, s := testValue(t, r, stateValues)
	planValues := clusterValues(verRef(1), verRef(1), 2, "")
	planValues[onDestroyBusyAttribute] = str(destroyCancels)
	planValues["state"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planValues["node_count"] = tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	planRaw, _ := testValue(t, r, planValues)

	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics.Errors())
	}
	// Every wait polls immediately. Count reads as well as writes so a
	// slow test runner cannot look like a wait for the cluster.
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 0 {
		t.Errorf("the update sent %v, want nothing", calls)
	}
	if got := stateAttr(t, resp.State, onDestroyBusyAttribute); got != destroyCancels {
		t.Errorf("on_destroy_busy in state = %q, want %q", got, destroyCancels)
	}
	if got := stateAttr(t, resp.State, "state"); got != "updating" {
		t.Errorf("state = %q, want the prior %q", got, "updating")
	}
}

// A plan can change a value the platform reads as the same, such as pinning
// `cluster_type` to the version the cluster is already bound to. That sends
// nothing either, but the state it writes is the plan's, or Terraform reports
// the result as inconsistent with the plan.
func TestAnUpdateThatSendsNothingRecordsThePlan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("the update sent %s %s", r.Method, r.URL.Path)
		writeJSON(w, map[string]any{"id": "c1", "state": "active"})
	}))
	t.Cleanup(server.Close)

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	stateRaw, s := testValue(t, r, clusterValues(upgradeTypeRef, verRef(1), 2, "active"))
	planValues := clusterValues(verRef(1), verRef(1), 2, "")
	planValues["state"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planValues["node_count"] = tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	planRaw, _ := testValue(t, r, planValues)

	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics.Errors())
	}
	if got := stateAttr(t, resp.State, "cluster_type"); got != verRef(1) {
		t.Errorf("cluster_type = %q, want the plan's %q", got, verRef(1))
	}
	if got := stateAttr(t, resp.State, "state"); got != "active" {
		t.Errorf("state = %q, want the prior %q for what the plan left unknown", got, "active")
	}
}

// An import adopts every pool, so a configuration that names only the workers
// plans dropping the control plane's pool from node_pool. That sends nothing.
// On a cluster still `creating` the update waits for the create, as a resume
// does, and records it `active`: the plan promised that wait. It waits under
// the create's timeout, not the update's, which a hardware create outlasts.
func TestNarrowingNodePoolOnACreatingClusterWaitsAndSendsNothing(t *testing.T) {
	var mu sync.Mutex
	var calls []string
	reads := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != http.MethodGet {
			calls = append(calls, r.Method+" "+r.URL.Path)
		}
		state := "creating"
		if reads++; reads > 3 {
			state = "active"
		}
		writeJSON(w, map[string]any{"id": "c1", "uid": identityHeld, "state": state})
	}))
	t.Cleanup(server.Close)

	obj := clusterPoolTFType()
	pool := clusterPoolTFValue

	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, 10*time.Second))
	stateValues := clusterValues(verRef(1), verRef(1), 1, "creating")
	stateValues["node_pool"] = tftypes.NewValue(tftypes.Map{ElementType: obj},
		map[string]tftypes.Value{"control-plane": pool(1), "workers": pool(1)})
	stateRaw, s := testValue(t, r, stateValues)
	planValues := clusterValues(verRef(1), verRef(1), 1, "")
	planValues["state"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	planValues["node_count"] = tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	planRaw, _ := testValue(t, r, planValues)

	resp := resource.UpdateResponse{State: tfsdk.State{Raw: planRaw, Schema: s.Schema}}
	r.Update(context.Background(), resource.UpdateRequest{
		State: tfsdk.State{Raw: stateRaw, Schema: s.Schema},
		Plan:  tfsdk.Plan{Raw: planRaw, Schema: s.Schema},
	}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Update: %v", resp.Diagnostics.Errors())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 0 {
		t.Errorf("the update sent %v, want nothing", calls)
	}
	if got := stateAttr(t, resp.State, "state"); got != "active" {
		t.Errorf("state = %q, want %q once the create finished", got, "active")
	}
}

// A destroy's warning about its cancel says how the cancel ended, from the
// operation the settled cluster reports, never "did not finish" for one that
// did.
func TestADestroySaysHowItsCancelEnded(t *testing.T) {
	was := clusterNow{found: true, state: k0rdent.ClusterStateCreating, execution: "e1",
		status: k0rdent.OperationStatusRunning}
	for _, tc := range []struct {
		name  string
		after clusterNow
		says  []string
		never string
	}{
		{"cancelled", clusterNow{found: true, state: k0rdent.ClusterStateFailed, execution: "e1",
			status: k0rdent.OperationStatusCancelled},
			[]string{"Cancelled the cluster's in-flight operation", "reads `cancelled`", "did not finish"}, "landed"},
		{"finished anyway", clusterNow{found: true, state: k0rdent.ClusterStateActive, execution: "e1",
			status: k0rdent.OperationStatusSucceeded},
			[]string{"finished before the cancel took effect", "reads `succeeded`", "`active`", "Nothing was cancelled"},
			"did not finish"},
		{"failed first", clusterNow{found: true, state: k0rdent.ClusterStateFailed, execution: "e1",
			status: k0rdent.OperationStatusFailed},
			[]string{"failed before the cancel took effect", "reads `failed`", "Nothing was cancelled"}, "did not finish"},
		{"another operation", clusterNow{found: true, state: k0rdent.ClusterStateActive, execution: "e2",
			status: k0rdent.OperationStatusSucceeded},
			[]string{"Asked the platform to cancel", "operation `e2` reading `succeeded`", "can't be read"}, "did not finish"},
		{"gone", clusterNow{},
			[]string{"Asked the platform to cancel", "gone by the next read"}, "did not finish"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var diags diag.Diagnostics
			warnCancelEnded(&diags, k0rdent.ClusterStateCreating, was, tc.after)
			if diags.HasError() || len(diags.Warnings()) != 1 {
				t.Fatalf("want one warning, got %v", diags)
			}
			said := diags.Warnings()[0].Summary() + " " + diags.Warnings()[0].Detail()
			for _, want := range tc.says {
				if !strings.Contains(said, want) {
					t.Errorf("the warning doesn't say %q: %s", want, said)
				}
			}
			if strings.Contains(said, tc.never) {
				t.Errorf("the warning says %q: %s", tc.never, said)
			}
		})
	}
}

// A cancel and a delete go by id. If the row's cluster is deleted outside
// Terraform and another tool makes one under the id while a destroy runs, the
// destroy must not cancel or delete that one. Every read before a cancel or a
// delete checks the uid: another one there means the row's cluster is gone,
// so nothing more is sent, the destroy succeeds so Terraform drops the row,
// and a warning names both uids.
func TestDestroySendsNothingToAnotherClusterUnderTheID(t *testing.T) {
	const ours = "00000000-0000-4000-8000-0000000000aa"
	for _, tc := range []struct {
		name string
		api  *cancelAPI
		// calls is every cancel and delete sent, all to the row's cluster.
		calls string
	}{
		{"at the first read", &cancelAPI{state: "active", replacedOnRead: 1}, ""},
		{"after a refused delete, before the cancel", &cancelAPI{state: "creating", replacedOnRead: 3}, "delete"},
		{"after a cancel refused for a stale operation", &cancelAPI{state: "creating", moves: 1, replacedOnRead: 5}, "delete cancel"},
		{"while waiting for the cancel to settle", &cancelAPI{state: "creating", replacedOnRead: 5}, "delete cancel"},
		{"while waiting for the operation to finish", &cancelAPI{state: "updating", onBusy: destroyWaits, replacedOnRead: 4}, "delete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := tc.api
			api.uid, api.held = ours, ours
			resp := api.destroy(t)
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
			}
			if got := api.callList(); got != tc.calls {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
			if api.state != "creating" || api.uid != newcomer {
				t.Errorf("the other tool's cluster is %q with uid %q, want it untouched", api.state, api.uid)
			}
			// Once a delete was sent, the platform may have run it on either cluster.
			said := "sent nothing to it"
			if tc.calls != "" {
				said = "had already sent a delete when it found the other one"
			}
			var warned bool
			for _, w := range resp.Diagnostics.Warnings() {
				if strings.Contains(w.Summary(), `"c1" is another cluster now`) {
					warned = strings.Contains(w.Detail(), ours) && strings.Contains(w.Detail(), newcomer) &&
						strings.Contains(w.Detail(), said)
				}
				if strings.Contains(w.Summary(), "cancel") {
					t.Errorf("warned about a cancel ending: %s", w.Summary())
				}
			}
			if !warned {
				t.Errorf("no warning naming both uids: %v", resp.Diagnostics)
			}
		})
	}
}

// A destroy whose first read fails sends no DELETE when the row holds a uid,
// since only the read tells its cluster from another made under the id. It
// stops there, with the read's error alone: it sent no delete, so it waits
// for none. A row holding none can't tell them apart anyway, and sends the
// DELETE as before.
func TestDestroySendsNothingUncheckedWhenTheReadFails(t *testing.T) {
	const ours = "00000000-0000-4000-8000-0000000000aa"
	for _, tc := range []struct{ name, held, calls string }{
		{"uid recorded", ours, ""},
		{"none recorded", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &cancelAPI{state: "active", uid: ours, held: tc.held, readsFail: true}
			resp := api.destroy(t)
			if got := api.callList(); got != tc.calls {
				t.Errorf("calls = %q, want %q", got, tc.calls)
			}
			if tc.held == "" {
				if !resp.Diagnostics.HasError() {
					t.Error("missing ownership did not stop destroy")
				}
				return
			}
			errs := resp.Diagnostics.Errors()
			if len(errs) != 1 || errs[0].Summary() != "Could not read the cluster before deleting it" {
				t.Errorf("want the read's error alone, got %v", resp.Diagnostics)
			}
			for _, d := range resp.Diagnostics {
				if strings.Contains(d.Summary()+d.Detail(), "finish deleting") {
					t.Errorf("waited for a delete it never sent: %s: %s", d.Summary(), d.Detail())
				}
			}
		})
	}
}

func TestDirectCancel404StopsDestroy(t *testing.T) {
	const ours = "00000000-0000-4000-8000-0000000000aa"
	api := &cancelAPI{state: "creating", uid: ours, held: ours, cancelStatus: http.StatusNotFound}
	resp := api.destroy(t)
	if resp.Diagnostics.HasError() {
		t.Fatalf("destroy after a cancel 404: %v", resp.Diagnostics.Errors())
	}
	if got := api.callList(); got != "delete cancel" {
		t.Fatalf("destroy calls = %q, want delete cancel without another delete", got)
	}
}

func TestDestroyStopsWhenCancelWaitFindsAbsence(t *testing.T) {
	const ours = "00000000-0000-4000-8000-0000000000aa"
	for _, tc := range []struct {
		name        string
		afterCancel string
		goneRead    int
		onBusy      string
	}{
		{name: "cancel response then 404", afterCancel: "gone"},
		{name: "cancel gate sees 404", goneRead: 4},
		{name: "busy wait then 404", goneRead: 3, onBusy: destroyWaits},
		{name: "another UID before a resend", goneRead: 3, onBusy: destroyWaits},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := &cancelAPI{state: "creating", uid: ours, held: ours, afterCancel: tc.afterCancel, onBusy: tc.onBusy}
			if tc.name == "another UID before a resend" {
				api.replacedOnRead = tc.goneRead
			} else {
				api.goneAfterRead = tc.goneRead
			}
			resp := api.destroy(t)
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy after confirmed absence: %v", resp.Diagnostics.Errors())
			}
			want := "delete"
			if tc.afterCancel != "" {
				want = "delete cancel"
			}
			if got := api.callList(); got != want {
				t.Fatalf("destroy calls = %q, want %q", got, want)
			}
		})
	}
}

// A row holding the uid of the cluster it reads is destroyed as before, but
// a row holding none must stop before the first mutation.
func TestDestroyDeletesTheClusterItHolds(t *testing.T) {
	const ours = "00000000-0000-4000-8000-0000000000aa"
	for _, tc := range []struct{ name, held string }{{"same uid", ours}, {"none recorded", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			api := &cancelAPI{state: "creating", uid: ours, held: tc.held}
			resp := api.destroy(t)
			if tc.held == "" {
				checkUnboundCluster(t, api, resp)
				return
			}
			if resp.Diagnostics.HasError() {
				t.Fatalf("destroy: %v", resp.Diagnostics.Errors())
			}
			if got := api.callList(); got != "delete cancel delete" {
				t.Errorf("calls = %q", got)
			}
			if api.state != "" {
				t.Errorf("the cluster is still %s", api.state)
			}
		})
	}
}

// A change's wait that times out while the cluster reads `failed` reports the
// failure, never that the change is still running. One that times out while
// the cluster is still `updating` does say so.
func TestAChangeWaitThatStopsOnAFailedClusterDoesNotSayItIsStillRunning(t *testing.T) {
	t.Parallel()
	const stillRunning = "The change is still running on the platform"
	for _, c := range []struct {
		state       k0rdent.ClusterState
		wantRunning bool
	}{
		{k0rdent.ClusterStateFailed, false},
		{k0rdent.ClusterStateUpdating, true},
	} {
		reason, message := k0rdent.StateReasonRESERVATIONFAILED, "no hosts could be reserved"
		body := k0rdent.Cluster{State: &c.state, StateReason: &reason, StateMessage: &message}
		cfg := waitConfig{Timeout: 50 * time.Millisecond, Interval: time.Millisecond, ProvisionalFailureWindow: time.Hour}
		err := clusterStates.awaitSettled(context.Background(), cfg, "the cluster to finish scaling",
			func(context.Context) (*k0rdent.Cluster, *http.Response, []byte, error) {
				return &body, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil, nil
			})
		var diags diag.Diagnostics
		addClusterWaitError(&diags, "The cluster did not settle after scaling", changeKeepsRunning, err)
		if len(diags) != 1 {
			t.Fatalf("%s: %d diagnostics, want 1", c.state, len(diags))
		}
		detail := diags[0].Detail()
		if got := strings.Contains(detail, stillRunning); got != c.wantRunning {
			t.Errorf("%s: says the change is still running: %v, want %v:\n%s", c.state, got, c.wantRunning, detail)
		}
		if c.state == k0rdent.ClusterStateFailed {
			for _, want := range []string{"At the last read, the platform reports the cluster as failed",
				"Nothing was deleted", "`terraform plan` warns with the platform's reason"} {
				if !strings.Contains(detail, want) {
					t.Errorf("failed: doesn't say %q:\n%s", want, detail)
				}
			}
		}
	}
}

// A failed-create replacement whose cluster is already gone ends its delete
// as any destroy that reads 404 does: with success and nothing sent.
func TestReplacementDeleteSucceedsWhenTheClusterIsGone(t *testing.T) {
	const held = "00000000-0000-4000-8000-000000000009"
	api := &cancelAPI{state: "", held: held, uid: held}
	server := api.serve(t)
	r := withMeta(&clusterResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "failed"))
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	req := resource.DeleteRequest{State: st}
	freshPrivate(t, &req.Private, nil)
	ctx := context.Background()
	if d := recordUID(ctx, req.Private, held); d.HasError() {
		t.Fatal(d)
	}
	mark := createRecord{UID: held, Execution: "e1", CompletedAt: time.Date(2026, 9, 21, 0, 20, 0, 1, time.UTC)}
	if d := mark.save(ctx, req.Private); d.HasError() {
		t.Fatal(d)
	}
	resp := resource.DeleteResponse{State: st}
	r.Delete(ctx, req, &resp)
	if resp.Diagnostics.HasError() || api.callList() != "" {
		t.Errorf("calls %q, diagnostics:\n%s", api.callList(), diagText(resp.Diagnostics))
	}
}

// A destroy plan over a cluster made under a create token gives no untaint
// advice, though the destroy has no configuration to read the token from.
func TestTheBusyDestroyWarningReadsTheTokenMark(t *testing.T) {
	r := &clusterResource{}
	raw, s := testValue(t, r, clusterValues(verRef(1), verRef(1), 2, "updating"))
	for _, marked := range []bool{false, true} {
		var diags diag.Diagnostics
		warnOnBusyDestroy(context.Background(), tfsdk.State{Raw: raw, Schema: s.Schema}, createRecord{TokenSent: marked}, &diags)
		if strings.Contains(diagText(diags), "terraform untaint") == marked {
			t.Errorf("token mark %t:\n%s", marked, diagText(diags))
		}
	}
}

// Only the scale the apply sent, settled with its operation `cancelled`, is
// reported as cancelled: a scale that landed, or a later operation, isn't.
func TestAScaleIsReportedCancelledOnlyWhenItsOperationWas(t *testing.T) {
	t.Parallel()
	var body k0rdent.ClusterScaleRequest
	if err := json.Unmarshal([]byte(`{"nodePools":[{"id":"workers","nodeCount":3}]}`), &body); err != nil {
		t.Fatal(err)
	}
	settled := func(execution string, status k0rdent.OperationStatus) k0rdent.Cluster {
		state := k0rdent.ClusterStateActive
		return k0rdent.Cluster{Id: "c", State: &state, NodePools: []k0rdent.ClusterNodePool{{Id: "workers", NodeCount: 2}},
			Operation: &k0rdent.Operation{ExecutionId: &execution, Status: &status}}
	}
	for _, tc := range []struct {
		name, execution string
		after           k0rdent.Cluster
		summary         string
	}{
		{"cancelled", "scale-1", settled("scale-1", k0rdent.OperationStatusCancelled), "The scale was cancelled"},
		{"landed", "scale-1", settled("scale-1", k0rdent.OperationStatusSucceeded), ""},
		{"another operation cancelled", "scale-1", settled("scale-2", k0rdent.OperationStatusCancelled), "The scale could not be confirmed"},
		{"ID-less response and another operation cancelled", "", settled("scale-2", k0rdent.OperationStatusCancelled), ""},
	} {
		var diags diag.Diagnostics
		addObservedScaleOutcomeError(&diags, tc.execution, body, cluster.FromWire(tc.after))
		if tc.summary == "" && len(diags) == 0 {
			continue
		}
		if len(diags) != 1 || !diags.HasError() || diags[0].Summary() != tc.summary {
			t.Errorf("%s: want %q, got %v", tc.name, tc.summary, diags)
			continue
		}
		if !strings.Contains(diags[0].Detail(), "2 node(s) in `workers` (requested 3)") {
			t.Errorf("%s: %s", tc.name, diags[0].Detail())
		}
	}
}

func TestAClusterDestroyThatLostADeleteAnswerSaysSo(t *testing.T) {
	t.Parallel()
	for _, c := range []lostDeleteCase{
		{name: "502,409 then failed read", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readFails},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,500", deletes: []scriptedDelete{answered(502), answered(500)},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502 forever", outage: true, deletes: []scriptedDelete{answered(502)},
			want:       lostDeleteWant{deleteMayHaveLanded, 7, ""},
			heldAdvice: lostClusterDeleteAdvice("active"),
			heldWant:   &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
		{name: "drop forever", outage: true, deletes: []scriptedDelete{dropped},
			firstLine:  `Delete "HOST/v1/regions/test/projects/test/compute/clusters/c1": EOF`,
			heldAdvice: lostClusterDeleteAdvice("active"),
			heldWant:   &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
		{name: "502,409 then active (asks again until gives up)", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("active")},
			// With a held UID, the lost 502 is one of the three tries.
			want:     lostDeleteWant{deleteMayHaveLanded, 1 + maxDeleteAsks, ""},
			heldWant: &lostDeleteWant{deleteMayHaveLanded, maxDeleteAsks, ""}},
		{name: "502,409 then deleting then gone", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("deleting"), readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "502,409 then gone", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "409 alone then failed read", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readFails},
			correlationMethod: http.MethodGet,
			want:              lostDeleteWant{deleteErred, 1, "Could not read the cluster after the platform refused to delete it\nThe platform answered 500 Internal Server Error.\n\nfollow-up read failed\n\nThe platform returned a server error. Apply again later. If it keeps failing, report it to the platform team with the time of the failure and any operation or request IDs shown below.\n\nOperation id: <operation-id> (attempt 1)\n\nRequest id: req-123\n"}},
		{name: "502,409 then deleting forever (timeout)", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,202 then deleting forever (timeout)", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "202 then deleting forever (timeout)", deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteErred, 1, "The cluster did not finish deleting\ntimed out waiting for the operation to settle: waited 1s for the cluster to finish deleting, which is as long as the timeout allows. It was still `deleting` at the last read. The operation may still be running on the platform: the provider never cancels one because it stopped waiting, so read the resource again before assuming it failed. Raise the resource's `timeouts` block, or `operation_timeout` in the provider block, or set K0RDENT_OPERATION_TIMEOUT, if this is normal for your landscape\n\nThe cluster stays in state while the platform carries on deleting it. Next: run `terraform destroy` again. It reads the cluster first and waits for this same delete rather than sending another. If a delete routinely takes this long, raise `delete` in the resource's `timeouts` block and apply before destroying, since a destroy reads its timeout from state. That doesn't work for a tainted cluster: apply replaces it, and the destroy half of that replacement still reads the old timeout. Nor does it work while the platform deletes a cluster that never finished creating: that apply is refused, so run `terraform destroy` again instead. For a tainted cluster, run the same command again, using a fresh plan if you applied a saved plan.\n"}},
		{name: "202 then wait read drops", outage: true, deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("deleting"), readDrops},
			correlationMethod: http.MethodGet,
			want:              lostDeleteWant{deleteErred, 1, "The cluster did not finish deleting\nGet \"HOST/v1/regions/test/projects/test/compute/clusters/c1\": EOF\n\nOperation id: <operation-id> (attempt 7)\n\nRequest id: unavailable\n"}},
		{name: "preread drops", outage: true, deletes: []scriptedDelete{answered(202)}, pre: []scriptedRead{readDrops},
			correlationMethod: http.MethodGet,
			want:              lostDeleteWant{deleteErred, 1, "The cluster did not finish deleting\nthe platform reports the cluster as \"active\" after the delete was accepted\n\nThe platform ended this delete without deleting it, and the cluster stays in state. Next: run `terraform destroy` again, which asks the platform to delete it again.\n\nIf that fails the same way, the platform can't finish deleting it. Pass the details above to whoever runs the landscape. To stop managing the cluster until then, without editing state by hand, delete its block from the configuration and add this one, replacing <address> with this resource's address, such as k0rdent_kubernetes_cluster.example:\n\n    removed {\n      from = <address>\n      lifecycle {\n        destroy = false\n      }\n    }\n\nThen `terraform apply`. Terraform forgets the cluster and leaves it on the platform, and the plan shows that before anything happens. This needs Terraform 1.7 or later.\n"},
			heldWant:          &lostDeleteWant{deleteErred, 0, "Could not read the cluster before deleting it\nGet \"HOST/v1/regions/test/projects/test/compute/clusters/c1\": EOF\n\nOperation id: <operation-id> (attempt 7)\n\nRequest id: unavailable\n"}},
		{name: "502 then confirm read fails", deletes: []scriptedDelete{answered(502), answered(202)}, pre: []scriptedRead{readsIn("active"), readsIn("active"), readFails},
			want:     lostDeleteWant{deleteMayHaveLanded, 2, ""},
			heldWant: &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
		{name: "502,409 then updating no exec (cancel)", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("updating")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409 then updating exec, cancel 500", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsRunning("updating", "e1")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409 then updating (wait) timeout", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("updating")}, onBusy: destroyWaits,
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409 then unknown state", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("weird")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "409 alone then active", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readsIn("active")},
			correlationMethod: http.MethodDelete,
			want:              lostDeleteWant{deleteErred, 3, "Could not delete the cluster\nThe platform answered 409 Conflict.\n\ndelete answer\n\nOperation id: <operation-id> (attempt 3)\n\nRequest id: req-123\n"}},
		{name: "500 alone", deletes: []scriptedDelete{answered(500)},
			correlationMethod: http.MethodDelete,
			want:              lostDeleteWant{deleteErred, 1, "Could not delete the cluster\nThe platform answered 500 Internal Server Error.\n\ndelete answer\n\nThe platform returned a server error. Run the same command again later. If it keeps failing, report it to the platform team with the time of the failure and any operation or request IDs shown below.\n\nOperation id: <operation-id> (attempt 1)\n\nRequest id: req-123\n"}},
		{name: "502,409 then another", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsAnother},
			want:     lostDeleteWant{deleteMayHaveLanded, 4, ""},
			heldWant: &lostDeleteWant{deleteFoundAnother, 2, "The cluster \"c1\" is another cluster now\nThis state's cluster \"c1\" has uid 00000000-0000-4000-8000-000000000009. The platform's cluster under that id has uid 00000000-0000-4000-8000-000000000123, so the one this state was for was deleted, and another was created under the same id. The destroy had already sent a delete when it found the other one. The last read didn't show the other one being deleted. The destroy dropped this state's cluster and sent nothing more.\n"}},
		{name: "409 alone then updating no exec", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readsIn("updating")},
			want: lostDeleteWant{deleteErred, 1, "Could not cancel the cluster's in-flight operation\nthe cluster is updating and reports no operation.executionId\n\nThe cluster is `updating`, and the platform deletes a cluster only once it is `active` or `failed`, so the destroy cancels the running operation first. The platform cancels an operation only by the id in the cluster's `operation.executionId`, and the cluster names none, so there was nothing to cancel. Nothing was deleted and the cluster stays in state. Once the cluster names its operation, or settles, the destroy can be run again.\n"}},
		{name: "409 alone then updating wait timeout", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readsIn("updating")}, onBusy: destroyWaits,
			want: lostDeleteWant{deleteErred, 1, "The cluster's operation did not finish before the destroy timed out\ntimed out waiting for the operation to settle: waited 1s for the cluster's operation to finish, which is as long as the timeout allows. The operation may still be running on the platform: the provider never cancels one because it stopped waiting, so read the resource again before assuming it failed. Raise the resource's `timeouts` block, or `operation_timeout` in the provider block, or set K0RDENT_OPERATION_TIMEOUT, if this is normal for your landscape\n\nThe cluster is `updating`, and `on_destroy_busy` is `wait`, so the destroy waited for that operation to finish rather than cancel it, and the delete timeout ran out first. Nothing was deleted and the cluster stays in state. Run the destroy again to keep waiting, raise `timeouts.delete`, or set `on_destroy_busy = \"cancel\"` and apply before destroying to cancel the operation instead. That apply sends nothing and doesn't wait. If the cluster is tainted, run `terraform untaint` on it first, or the apply replaces it rather than recording the change. To cancel the operation and keep the cluster, invoke the `k0rdent_cluster_cancel_operation` action, which needs Terraform 1.14 or later.\n"}},
		{name: "202 then failed", deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("failed")},
			want: lostDeleteWant{deleteErred, 1, "The cluster did not finish deleting\nthe platform reports the cluster as failed\n\nThe platform ended this delete without deleting it, and the cluster stays in state. Next: run `terraform destroy` again, which asks the platform to delete it again.\n\nIf that fails the same way, the platform can't finish deleting it. Pass the details above to whoever runs the landscape. To stop managing the cluster until then, without editing state by hand, delete its block from the configuration and add this one, replacing <address> with this resource's address, such as k0rdent_kubernetes_cluster.example:\n\n    removed {\n      from = <address>\n      lifecycle {\n        destroy = false\n      }\n    }\n\nThen `terraform apply`. Terraform forgets the cluster and leaves it on the platform, and the plan shows that before anything happens. This needs Terraform 1.7 or later.\n"}},
		{name: "502,202 then failed", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("failed")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "drop then 409 then failed read", deletes: []scriptedDelete{dropped, answered(409)}, final: []scriptedRead{readFails},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "preread deleting then timeout", deletes: []scriptedDelete{answered(202)}, pre: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteErred, 0, "The cluster did not finish deleting\ntimed out waiting for the operation to settle: waited 1s for the cluster to finish deleting, which is as long as the timeout allows. It was still `deleting` at the last read. The operation may still be running on the platform: the provider never cancels one because it stopped waiting, so read the resource again before assuming it failed. Raise the resource's `timeouts` block, or `operation_timeout` in the provider block, or set K0RDENT_OPERATION_TIMEOUT, if this is normal for your landscape\n\nThe cluster stays in state while the platform carries on deleting it. Next: run `terraform destroy` again. It reads the cluster first and waits for this same delete rather than sending another. If a delete routinely takes this long, raise `delete` in the resource's `timeouts` block and apply before destroying, since a destroy reads its timeout from state. That doesn't work for a tainted cluster: apply replaces it, and the destroy half of that replacement still reads the old timeout. Nor does it work while the platform deletes a cluster that never finished creating: that apply is refused, so run `terraform destroy` again instead. For a tainted cluster, run the same command again, using a fresh plan if you applied a saved plan.\n"}},
		{name: "502,409 then updating exec, cancel 202, stays updating", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsRunning("updating", "e2")}, cancel: http.StatusAccepted,
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,202 then deleting then gone", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("deleting"), readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "drop,202 then gone", deletes: []scriptedDelete{dropped, answered(202)}, final: []scriptedRead{readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "502 then confirm read deleting then timeout", deletes: []scriptedDelete{answered(502), answered(202)}, pre: []scriptedRead{readsIn("active"), readsIn("active"), readsIn("deleting")}, final: []scriptedRead{readsIn("deleting")},
			want:     lostDeleteWant{deleteMayHaveLanded, 2, ""},
			heldWant: &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held UID %t", c.name, held), func(t *testing.T) {
				t.Parallel()
				s := newDeleteScript(c)
				got, text := runScriptedClusterDestroy(t, c, s, held)
				if !held && c.name != "preread deleting then timeout" {
					if s.sentCount() != 0 || got != deleteErred || !strings.Contains(text, "import") {
						t.Fatalf("unbound destroy: %d deletes, outcome %v: %s", s.sentCount(), got, text)
					}
					return
				}
				checkLostDelete(t, c, "cluster", held, s, got, text)
			})
		}
	}
}

func TestClusterDeleteRecoveryNamesWhenToRetryDestroy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := withMeta(&clusterResource{}, &Meta{Wait: waitConfig{Interval: time.Millisecond}})
	var cancelled diag.Diagnostics
	r.awaitDestroyCancel(ctx, func(context.Context) (clusterNow, error) { return clusterNow{}, context.Canceled },
		clusterNow{execution: "operation-1"}, &cancelled)

	for name, pair := range map[string][2]string{
		"cancel wait":    {diagText(cancelled), "Run `terraform destroy` again"},
		"cancel refused": {destroyCancelAdvice(clusterNow{state: "updating"}, clusterNow{}), "the destroy can be run again"},
		"cancel moved": {destroyCancelAdvice(clusterNow{state: "updating", execution: "operation-1"},
			clusterNow{state: "updating", execution: "operation-2"}), "then run the destroy again"},
		"busy timeout": {awaitTimedOutAdvice("updating", false), "Run the destroy again to keep waiting"},
	} {
		if got := strings.Count(pair[0], pair[1]); got != 1 {
			t.Errorf("%s contains %q %d times, want once:\n%s", name, pair[1], got, pair[0])
		}
	}
	const stateTiming = "set `on_destroy_busy = \"cancel\"` and apply before destroying to cancel the operation instead. " +
		"That apply sends nothing and doesn't wait."
	if text := awaitTimedOutAdvice("updating", false); !strings.Contains(text, stateTiming) {
		t.Errorf("busy timeout advice doesn't explain when the setting reaches state:\n%s", text)
	}
}

func runScriptedClusterDestroy(t *testing.T, c lostDeleteCase, s *deleteScript, held bool) (deleteOutcome, string) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.recordRequest(r)
		answerScriptedCluster(t, c, s, w, r)
	}))
	t.Cleanup(server.Close)
	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(noWaitRetry(testTransport(t))))
	if err != nil {
		t.Fatal(err)
	}
	wait := quickWait
	if c.outage {
		wait = noOutageWait
	}
	r := withMeta(&clusterResource{}, &Meta{Client: client, Region: "test", Project: "test", Wait: wait})
	uid := ""
	if held {
		uid = identityHeld
	}
	var diags diag.Diagnostics
	h := heldTestCluster(r, uid)
	ctx := clusterDeleteContext(t.Context(), h, heldPin(t.Context(), nil, h.target, h.id, h.uid), createRecord{}, false, replacementToken{})
	(&clusterDelete{r: r, h: h, onBusy: cmp.Or(c.onBusy, destroyCancels), diags: &diags}).destroy(ctx)
	return outcomeOf(diags, deleteAccepted), strings.ReplaceAll(diagText(diags), server.URL, "HOST")
}

func answerScriptedCluster(t *testing.T, c lostDeleteCase, s *deleteScript, w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodDelete:
		s.answerDelete(t, w)
		return
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel") && c.cancel == http.StatusAccepted:
		w.WriteHeader(http.StatusAccepted)
		return
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
		writeTestError(t, w, http.StatusInternalServerError, "cancel failed")
		return
	}
	next := s.nextRead()
	switch {
	case next.drop:
		hijackAndClose(t, w)
	case next.status == http.StatusNotFound:
		writeTestError(t, w, http.StatusNotFound, "not found")
	case next.status == http.StatusInternalServerError:
		writeTestError(t, w, http.StatusInternalServerError, "follow-up read failed")
	default:
		writeJSON(w, scriptedClusterBody(next))
	}
}

func scriptedClusterBody(next scriptedRead) map[string]any {
	body := map[string]any{"id": "c1", "state": next.state, "uid": identityHeld}
	if next.other {
		body["uid"] = identityOther
	}
	if next.execution != "" {
		body["operation"] = map[string]any{"executionId": next.execution}
	}
	return body
}

func checkUnboundCluster(t *testing.T, api *cancelAPI, resp resource.DeleteResponse) {
	t.Helper()
	if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "import") || api.callList() != "" || api.state != "creating" {
		t.Fatalf("unbound destroy: %v %v", api.calls, resp.Diagnostics)
	}
}
