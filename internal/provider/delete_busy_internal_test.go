package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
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

const wantDeleteRetryAdvice = "Next: run the command that asked for this delete again: `terraform apply` " +
	"if it came from removing or replacing the resource, otherwise `terraform destroy`. " +
	"If that command applied a saved plan, make a new plan and apply it."

// busyDeleteAPI is one resource running an operation, as an apply stopped
// mid-create or another run's update leaves it. It reads busy for busyReads
// reads, then `active`. A DELETE while it's busy is refused with a 409
// carrying reason, as the platform refuses a delete while an operation it
// can't cancel is running. A DELETE once it's `active` is taken, and the next
// read is the 404.
type busyDeleteAPI struct {
	body func(state string) map[string]any
	busy string
	// busyReads is how many reads say busy. Negative never settles.
	busyReads int
	// busyFromDelete starts the operation at the first DELETE, as another
	// run that started one between the destroy's read and its DELETE would.
	busyFromDelete bool
	// reason is the 409's details[].reason, CONFLICT_IN_USE when empty.
	reason string
	// settlesTo is where the operation leaves it: `active` when empty,
	// `deleting` for a delete another run started, "" with gone for one
	// that already finished.
	settlesTo string
	gone      bool
	// hangs is the method the API holds until its request context ends.
	hangs string
	stop  context.CancelFunc

	mu      sync.Mutex
	state   string
	reads   int
	deletes int
	refused int
}

func (a *busyDeleteAPI) serve(t *testing.T) *httptest.Server {
	t.Helper()
	reason := a.reason
	if reason == "" {
		reason = conflictInUse
	}
	server := httptest.NewServer(withProjectHostingRegion(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == a.hangs {
			if a.stop != nil {
				a.stop()
			}
			<-r.Context().Done()
			return
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		switch r.Method {
		case http.MethodDelete:
			a.deletes++
			if a.busyFromDelete && a.deletes == 1 {
				a.state = a.busy
			}
			switch a.state {
			case "":
				writeTestError(t, w, http.StatusNotFound, "not found")
			case a.busy:
				a.refused++
				writeTestJSON(t, w, http.StatusConflict, map[string]any{"error": map[string]any{
					"code": http.StatusConflict, "requestId": "req-409",
					"message": "conflict: it cannot be deleted in current state",
					"details": []map[string]any{{"reason": reason}},
				}})
			default:
				a.state = "deleting"
				w.WriteHeader(http.StatusNoContent)
			}
		case http.MethodGet:
			a.reads++
			switch a.state {
			case "":
				writeTestError(t, w, http.StatusNotFound, "not found")
				return
			case "deleting":
				writeTestJSON(t, w, http.StatusOK, a.body(a.state))
				a.state = "" // gone on the next read
				return
			}
			writeTestJSON(t, w, http.StatusOK, a.body(a.state))
			if a.state == a.busy && a.busyReads >= 0 {
				if a.busyReads--; a.busyReads <= 0 {
					a.state = a.settlesTo
					if a.state == "" && !a.gone {
						a.state = "active"
					}
				}
			}
		default:
			writeTestError(t, w, http.StatusMethodNotAllowed, r.Method+" "+r.URL.Path)
		}
	})))
	t.Cleanup(server.Close)
	return server
}

// busyKind is one resource kind a destroy waits out mid-operation, in one of
// the states the platform refuses its delete in.
type busyKind struct {
	name, busy string
	body       func(string) map[string]any
	set        map[string]tftypes.Value
	build      func(*Meta) resource.Resource
}

func busyKinds() []busyKind {
	network := func(s string) map[string]any {
		return map[string]any{"id": "x1", "type": "evpn", "state": s, "evpn": map[string]any{"type": "l3vpn"}}
	}
	subnet := func(m *Meta) resource.Resource { return withMeta(&subnetResource{}, m) }
	group := func(m *Meta) resource.Resource {
		return withMeta(&securityGroupResource{}, m)
	}
	peering := func(m *Meta) resource.Resource { return withMeta(&vpcPeeringResource{}, m) }
	net := func(m *Meta) resource.Resource { return withMeta(&networkResource{}, m) }
	instances := func(m *Meta) resource.Resource {
		return withMeta(&instanceGroupResource{}, m)
	}
	return []busyKind{
		{"subnet", "creating", stateBody("state"), map[string]tftypes.Value{"network": str("n1")}, subnet},
		{"security group", "creating", stateBody("state"), nil, group},
		{"security group", "updating", stateBody("state"), nil, group},
		{"VPC peering", "creating", stateBody("state"), map[string]tftypes.Value{"vpc": str("v1")}, peering},
		{"network", "creating", network, nil, net},
		{"network", "updating", network, nil, net},
		{"instance group", "updating", stateBody("state"), nil, instances},
	}
}

// destroyBusy runs the resource's own Delete against api with timeout as the
// provider's operation timeout.
func destroyBusy(t *testing.T, k busyKind, api *busyDeleteAPI, timeout time.Duration) diag.Diagnostics {
	t.Helper()
	return destroyBusyIn(context.Background(), t, k, api, timeout)
}

// destroyBusyIn is destroyBusy under ctx, which an interrupt cancels.
func destroyBusyIn(ctx context.Context, t *testing.T, k busyKind, api *busyDeleteAPI, timeout time.Duration) diag.Diagnostics {
	t.Helper()
	api.body = func(state string) map[string]any { b := k.body(state); b["uid"] = identityHeld; return b }
	api.busy = k.busy
	meta := resendingMeta(t, api.serve(t).URL)
	meta.Wait.Timeout = timeout
	// A wait that never settles polls until its timeout, and at 1µs it
	// would spin a CPU for all of it.
	meta.Wait.Interval = 10 * time.Millisecond
	r := k.build(meta)
	set := map[string]tftypes.Value{"id": str("x1")}
	for name, v := range k.set {
		set[name] = v
	}
	raw, s := testValue(t, r, set)
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	r.Delete(ctx, heldDelete(t, st, identityHeld), &resp)
	return resp.Diagnostics
}

// A destroy of a resource still being created or updated, as an interrupted
// apply leaves it, waits for the operation to finish and then deletes it,
// rather than failing on the 409 the platform answers until then. It sends
// one DELETE, after the operation finished.
func TestADestroyWaitsOutTheOperationBeforeDeleting(t *testing.T) {
	t.Parallel()
	for _, k := range busyKinds() {
		t.Run(k.name+" "+k.busy, func(t *testing.T) {
			t.Parallel()
			api := &busyDeleteAPI{busyReads: 3}
			api.state = k.busy
			if diags := destroyBusy(t, k, api, time.Minute); diags.HasError() {
				t.Fatalf("destroy failed: %s", diagText(diags))
			}
			if api.deletes != 1 || api.refused != 0 {
				t.Errorf("%d DELETEs, %d refused, want one, sent once the operation finished", api.deletes, api.refused)
			}
			if api.state != "" {
				t.Errorf("the destroy returned while the resource was still %q", api.state)
			}
		})
	}
}

// An operation another run starts between the destroy's read and its DELETE
// is refused the same way. The destroy reads the resource, finds it busy,
// waits for the operation, and sends the DELETE again.
func TestADestroyRefusedMidOperationWaitsAndSendsAgain(t *testing.T) {
	t.Parallel()
	for _, k := range busyKinds() {
		t.Run(k.name+" "+k.busy, func(t *testing.T) {
			t.Parallel()
			api := &busyDeleteAPI{busyReads: 3, busyFromDelete: true}
			api.state = "active"
			if diags := destroyBusy(t, k, api, time.Minute); diags.HasError() {
				t.Fatalf("destroy failed: %s", diagText(diags))
			}
			if api.deletes != 2 || api.refused != 1 {
				t.Errorf("%d DELETEs, %d refused, want the refused one and the one after the wait", api.deletes, api.refused)
			}
			if api.state != "" {
				t.Errorf("the destroy returned while the resource was still %q", api.state)
			}
		})
	}
}

// An operation that outlasts the delete timeout fails the destroy with
// nothing deleted and says what to do next. No DELETE is sent into it.
func TestADestroyThatOutwaitsItsTimeoutSaysToRunItAgain(t *testing.T) {
	t.Parallel()
	for _, k := range busyKinds() {
		t.Run(k.name+" "+k.busy, func(t *testing.T) {
			t.Parallel()
			api := &busyDeleteAPI{busyReads: -1}
			api.state = k.busy
			diags := destroyBusy(t, k, api, 2*time.Second)
			if !diags.HasError() {
				t.Fatal("a destroy that never got to delete reported success")
			}
			text := diagText(diags)
			for _, want := range []string{
				"The " + k.name + "'s operation did not finish before the destroy stopped waiting",
				"It was still `" + k.busy + "` at the last read",
				"The platform doesn't delete the " + k.name + " while it's ",
				"Nothing was deleted",
				"Next: run `terraform destroy` again, which waits for the same operation",
				"run the same command again, using a fresh plan if you applied a saved plan.",
				"raise `delete` in the resource's `timeouts` block",
				"since a destroy reads its timeout from state",
			} {
				if !strings.Contains(strings.Join(strings.Fields(text), " "), want) {
					t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
				}
			}
			// The states it names include the one this row is in.
			flat := strings.Join(strings.Fields(text), " ")
			if got := strings.Count(flat, "Next: run `terraform destroy` again"); got != 1 {
				t.Errorf("the retry advice appears %d times, want once:\n%s", got, text)
			}
			named := regexp.MustCompile("while it's ([^,]*), so the destroy waited").FindStringSubmatch(flat)
			if named == nil || !strings.Contains(named[1], "`"+k.busy+"`") {
				t.Errorf("the diagnostic doesn't name `%s` as a state the platform won't delete in:\n%s", k.busy, text)
			}
			if api.deletes != 0 {
				t.Errorf("%d DELETEs sent into a running operation", api.deletes)
			}
		})
	}
}

// A timeout that runs out in the destroy's read or in its DELETE, before
// there's a wait to stop, says what to do next too, as a wait's timeout does.
// Every kind whose destroy goes through startDelete is held to it.
func TestADestroyTimedOutBeforeItsWaitSaysToRunItAgain(t *testing.T) {
	t.Parallel()
	kinds := append(busyKinds(),
		busyKind{name: "instance group", body: func(s string) map[string]any {
			return map[string]any{"id": "x1", "clusterType": "/v1/regions/test/compute/cluster-types/t", "state": s}
		}, build: func(m *Meta) resource.Resource {
			return withMeta(&instanceGroupResource{}, m)
		}},
		busyKind{name: "project", body: stateBody("status"),
			set:   map[string]tftypes.Value{"organization_id": str("org-1"), "region": str("test")},
			build: func(m *Meta) resource.Resource { return withMeta(&projectResource{}, m) }},
	)
	seen := map[string]bool{}
	for _, hangs := range []string{http.MethodGet, http.MethodDelete} {
		for _, k := range kinds {
			// The resource reads `active` here, so one busy state per kind
			// is the whole case.
			if seen[hangs+k.name] {
				continue
			}
			seen[hangs+k.name] = true
			t.Run(hangs+"/"+k.name, func(t *testing.T) {
				t.Parallel()
				api := &busyDeleteAPI{hangs: hangs}
				api.state = "active"
				diags := destroyBusy(t, k, api, 500*time.Millisecond)
				if !diags.HasError() {
					t.Fatal("a destroy that timed out reported success")
				}
				text := strings.Join(strings.Fields(diagText(diags)), " ")
				for _, want := range []string{
					"The " + k.name + " did not finish deleting",
					"for the " + k.name + " to be deleted, which is as long as the timeout allows",
					wantDeleteRetryAdvice,
					"raise `delete` in the resource's `timeouts` block",
					"the destroy half of that replacement still reads the old timeout",
				} {
					if !strings.Contains(text, want) {
						t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
					}
				}
				if strings.Count(text, "if you applied a saved plan") != 0 ||
					strings.Count(text, "If that command applied a saved plan") != 1 {
					t.Errorf("the diagnostic should advise using a fresh plan once:\n%s", text)
				}
				if strings.Contains(text, "Run `terraform destroy` again instead") || strings.Contains(text, "Run the same command again instead") {
					t.Errorf("the diagnostic names a command that could be wrong for a replacement:\n%s", text)
				}
				if got := strings.Count(text, wantDeleteRetryAdvice); got != 1 {
					t.Errorf("the retry advice appears %d times, want once:\n%s", got, text)
				}
				if hangs == http.MethodGet && (k.name == "network" || k.name == "security group") {
					api.mu.Lock()
					deletes := api.deletes
					api.mu.Unlock()
					if deletes != 0 || !strings.Contains(text, "This destroy sent no delete") {
						t.Errorf("target check timed out before a delete, got %d DELETEs and:\n%s", deletes, text)
					}
				}
			})
		}
	}
}

// An interrupt that lands in the destroy's read gives the same next step,
// without the advice to raise the timeout, which didn't run out.
func TestADestroyInterruptedBeforeItsWaitSaysToRunItAgain(t *testing.T) {
	t.Parallel()
	k := busyKinds()[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	api := &busyDeleteAPI{hangs: http.MethodGet, stop: cancel, state: "active"}
	diags := destroyBusyIn(ctx, t, k, api, time.Minute)
	text := strings.Join(strings.Fields(diagText(diags)), " ")
	for _, want := range []string{
		"The subnet did not finish deleting",
		"the run was interrupted after",
		wantDeleteRetryAdvice,
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "raise `delete`") {
		t.Errorf("an interrupted destroy is told to raise its timeout:\n%s", text)
	}
}

// A destroy interrupted while it waits to resend a DELETE the platform
// answered 429 reports that answer and its request id. The platform did
// answer, so it isn't the stopped wait.
func TestADestroyInterruptedAfterA429KeepsTheAnswer(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeTestJSON(t, w, http.StatusOK, map[string]any{"id": "x1", "uid": identityHeld, "state": "active"})
			return
		}
		w.Header().Set("Retry-After", "5")
		writeTestJSON(t, w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
			"code": http.StatusTooManyRequests, "message": "rate limited", "requestId": "req-429",
		}})
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	transport := newRateLimitTransport(testTransport(t))
	transport.sleep = cancelOnRetryWait(t, transport.sleep, cancel)
	client, err := k0rdent.New(server.URL, k0rdent.WithTransport(transport))
	if err != nil {
		t.Fatalf("new test client: %v", err)
	}
	r := withMeta(&subnetResource{}, &Meta{Client: client, Region: "test", Project: "test",
		Wait: waitConfig{Timeout: time.Minute, Interval: 10 * time.Millisecond}})
	raw, s := testValue(t, r, map[string]tftypes.Value{"id": str("x1"), "network": str("n1")})
	st := tfsdk.State{Raw: raw, Schema: s.Schema}
	resp := resource.DeleteResponse{State: st}
	r.Delete(ctx, heldDelete(t, st, identityHeld), &resp)

	text := strings.Join(strings.Fields(diagText(resp.Diagnostics)), " ")
	for _, want := range []string{"Could not delete the subnet", "429", "Request id: req-429"} {
		if !strings.Contains(text, want) {
			t.Errorf("the diagnostic doesn't say %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "before the platform answered") {
		t.Errorf("the diagnostic says the platform never answered:\n%s", text)
	}
}

// A 409 with another reason isn't a delete that waiting lets through, even on
// a resource mid-operation, so it's reported at once, as before.
func TestADestroyRefusedForAnotherReasonMidOperationIsReported(t *testing.T) {
	t.Parallel()
	k := busyKinds()[0]
	api := &busyDeleteAPI{busyReads: 3, busyFromDelete: true, reason: "CONFLICT_IMMUTABLE"}
	api.state = "active"
	diags := destroyBusy(t, k, api, time.Minute)
	if !diags.HasError() || !strings.Contains(diagText(diags), "CONFLICT_IMMUTABLE") {
		t.Fatalf("want the platform's refusal, got: %s", diagText(diags))
	}
	if api.deletes != 1 {
		t.Errorf("%d DELETEs, want the refused one alone", api.deletes)
	}
}

// An operation that ends with the resource gone, or with a delete another run
// started, leaves nothing to send. The destroy sends no DELETE, and waits for
// that delete rather than meet its 409.
func TestADestroyWaitingOutAnOperationSendsNothingOnceTheResourceGoes(t *testing.T) {
	t.Parallel()
	for _, end := range []struct {
		name      string
		settlesTo string
		gone      bool
	}{
		{"deleting", "deleting", false},
		{"gone", "", true},
	} {
		for _, k := range busyKinds() {
			t.Run(end.name+"/"+k.name+" "+k.busy, func(t *testing.T) {
				t.Parallel()
				api := &busyDeleteAPI{busyReads: 3, settlesTo: end.settlesTo, gone: end.gone}
				api.state = k.busy
				if diags := destroyBusy(t, k, api, time.Minute); diags.HasError() {
					t.Fatalf("destroy failed: %s", diagText(diags))
				}
				if api.deletes != 0 {
					t.Errorf("%d DELETEs, want none", api.deletes)
				}
				if api.state != "" {
					t.Errorf("the destroy returned while the resource was still %q", api.state)
				}
			})
		}
	}
}

func heldDelete(t *testing.T, state tfsdk.State, uid string) resource.DeleteRequest {
	t.Helper()
	req := resource.DeleteRequest{State: state}
	setHeldUID(t, &req.Private, uid)
	return req
}
func setHeldUID[T any](t *testing.T, field *T, uid string) {
	t.Helper()
	freshPrivate(t, field, nil)
	writer, ok := any(*field).(privateWriter)
	if !ok {
		t.Fatal("private state must implement privateWriter")
	}
	if ds := recordUID(t.Context(), writer, uid); ds.HasError() {
		t.Fatal(ds)
	}
}
