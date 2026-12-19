package provider

import (
	"cmp"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

type createPollCase struct {
	name                                        string
	creatingReads, forbiddenReads, wantReads    int
	deleteForbidden                             int
	permission, mutation, keep                  bool
	timeout, wantError, requestID, forbiddenFor string
}

// The poll interval is 5ms, so 60 seconds of 403s is 12000 polls after the first.
func TestClusterCreatePollRecoversTransientForbidden(t *testing.T) {
	for _, tc := range []createPollCase{
		{name: "transient", forbiddenReads: 1, wantReads: 3},
		{name: "mid-wait", creatingReads: 3, forbiddenReads: 2, wantReads: 7, deleteForbidden: 2},
		{name: "permission", forbiddenReads: 10, wantReads: 1, permission: true,
			wantError: "missing cluster read permission", requestID: "poll-1"},
		{name: "permission mid-wait", creatingReads: 3, forbiddenReads: 10, wantReads: 4, permission: true,
			wantError: "missing cluster read permission", requestID: "poll-4"},
		{name: "mutation", mutation: true, wantError: "Forbidden", requestID: "create-1"},
		{name: "forbidden at deadline", creatingReads: 2, forbiddenReads: 10, wantReads: 4, timeout: "18ms",
			wantError: "403 Forbidden", requestID: "poll-4", forbiddenFor: "8ms"},
		{name: "exhausted", creatingReads: 3, forbiddenReads: 1 << 20, wantReads: 12004, timeout: "10m",
			wantError: "Forbidden", requestID: "poll-12004"},
		// Under keep the wait gives back the last tenth of the 500ms budget for
		// recording what it kept, so it stops at 450ms. That deadline and the
		// 90th poll land on the same instant, so either may win.
		{name: "keep on create timeout", forbiddenReads: 1, wantReads: 90, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.check(t) })
		})
	}
}

func (tc createPollCase) check(t *testing.T) {
	t.Helper()
	k := pendingKinds()["cluster"]
	uid := requireFixtureType[string](t, k.body["uid"])
	values := k.plan(t, k.build(&Meta{}))
	var id string
	if err := values[k.idAttr].As(&id); err != nil {
		t.Fatal(err)
	}
	timeout, wantState := cmp.Or(tc.timeout, "10s"), settledState
	if tc.keep {
		timeout, wantState = "500ms", creatingState
		values[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	}
	platform := &slowPlatform{t: t, id: id, body: k.body, createState: wantState}
	if tc.creatingReads > 0 {
		platform.createState = creatingState
	}
	fixture := &createPollFixture{t: t, test: tc, platform: platform.handler(), settle: platform.settle, reap: platform.reap, id: id, uid: uid}
	configured := &protocolHandlerProvider{t: t, handler: fixture,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	run := newProtocolRunWithProvider(t, "http://127.0.0.1:1", clusterResourceSuffix, values,
		map[string]string{"create": timeout}, configured)
	prior := tftypes.NewValue(run.obj, nil)
	plan := run.plan(prior, nil)
	got := run.apply(t.Context(), prior, plan)
	readsOK := fixture.reads == tc.wantReads || tc.keep && fixture.reads == tc.wantReads+1
	if fixture.posts != 1 || !readsOK {
		t.Errorf("create calls = %d, cluster reads = %d, want 1 and %d", fixture.posts, fixture.reads, tc.wantReads)
	}
	errs := diagnosticErrors(got.diags)
	if tc.wantError != "" {
		tc.checkError(t, got, errs)
		return
	}
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	conforms(t, plan.state, got.state)
	checkCreatePollState(t, got, uid, wantState, tc.keep)
	if !tc.keep {
		fixture.checkOrdinaryRead(t, run, got)
	}
	if tc.deleteForbidden > 0 {
		fixture.checkDeleteWait(t, run, got)
	}
}

func (tc createPollCase) checkError(t *testing.T, got applied, errs []string) {
	t.Helper()
	if len(errs) != 1 {
		t.Fatalf("want one create error, got %v", errs)
	}
	message := protoDiagText(got.diags)
	containsAll(t, "create error", message, tc.wantError, tc.requestID)
	if tc.forbiddenFor != "" {
		t.Log(message)
		containsAll(t, "create error", message, "for "+tc.forbiddenFor, "the wait stopped at the operation deadline")
		if strings.Contains(message, "Raise ") {
			t.Errorf("create error advises raising the timeout:\n%s", message)
		}
	}
}

func checkCreatePollState(t *testing.T, got applied, uid, wantState string, keep bool) {
	t.Helper()
	gotUID, gotState := recoveryValue(t, got.state, "uid"), protoStateOf(t, got.state)
	t.Logf("saved state UID=%s state=%s", gotUID, gotState)
	if !gotUID.Equal(str(uid)) || gotState != wantState {
		t.Fatalf("want %s with UID %s", wantState, uid)
	}
	if keep {
		containsAll(t, "kept create diagnostic", protoDiagText(got.diags), "State records it untainted")
		if !r3Marker(t, got.private) {
			t.Fatal("kept create lost the unfinished create marker")
		}
	}
}

type createPollFixture struct {
	t            *testing.T
	test         createPollCase
	platform     http.Handler
	settle, reap func()
	id, uid      string
	posts, reads int
	ordinaryRead bool
	// deletes and deleteReads count the DELETE and the reads after it.
	deletes, deleteReads int
}

func (f *createPollFixture) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	switch {
	case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/clusters"):
		f.posts++
		if f.test.mutation {
			f.forbidden(w, "POST", "create-1")
			return
		}
		f.t.Log("POST cluster: 201 UID", f.uid)
	case strings.HasSuffix(req.URL.Path, "/clusters/"+f.id) && f.deleting(w, req):
		return
	case req.Method == http.MethodGet && f.posts > 0 && strings.HasSuffix(req.URL.Path, "/clusters/"+f.id):
		f.reads++
		if f.ordinaryRead {
			f.forbidden(w, "GET during refresh", "refresh-1")
			return
		}
		requestID := fmt.Sprintf("poll-%d", f.reads)
		w.Header().Set("X-Request-Id", requestID)
		if f.reads > f.test.creatingReads && f.reads <= f.test.creatingReads+f.test.forbiddenReads {
			f.forbidden(w, "GET", requestID)
			return
		}
		if f.test.creatingReads > 0 && f.reads > f.test.creatingReads {
			f.settle()
		}
		f.t.Log("GET cluster: 200", requestID)
	}
	f.platform.ServeHTTP(w, req)
}

// deleting counts the DELETE and answers the reads after it. It reports whether it wrote the answer.
func (f *createPollFixture) deleting(w http.ResponseWriter, req *http.Request) bool {
	switch {
	case req.Method == http.MethodDelete:
		f.deletes++
	case req.Method != http.MethodGet || f.deletes == 0:
		return false
	default:
		f.deleteReads++
		if f.deleteReads <= f.test.deleteForbidden {
			f.forbidden(w, "GET while deleting", fmt.Sprintf("delete-poll-%d", f.deleteReads))
			return true
		}
		f.reap()
	}
	f.platform.ServeHTTP(w, req)
	return true
}

func (f *createPollFixture) forbidden(w http.ResponseWriter, method, requestID string) {
	body := map[string]any{"message": "Forbidden"}
	if f.test.permission {
		body = map[string]any{"error": map[string]any{
			"code": 403, "reason": "PERMISSION_DENIED", "message": "missing cluster read permission",
		}}
	}
	w.Header().Set("X-Request-Id", requestID)
	writeTestJSON(f.t, w, http.StatusForbidden, body)
	f.t.Logf("%s cluster: 403 %s", method, requestID)
}

func (f *createPollFixture) checkOrdinaryRead(t *testing.T, run *protocolRun, got applied) {
	t.Helper()
	f.ordinaryRead = true
	resp, err := run.ps.ReadResource(t.Context(), &tfprotov6.ReadResourceRequest{
		TypeName: run.typeName, CurrentState: run.dynamic(got.state), Private: got.private,
	})
	if err != nil || len(diagnosticErrors(resp.Diagnostics)) != 1 || f.reads != f.test.wantReads+1 {
		t.Fatalf("ordinary read = %v, %v, cluster reads = %d", resp, err, f.reads)
	}
	containsAll(t, "read error", protoDiagText(resp.Diagnostics), "Forbidden", "refresh-1")
}

// The delete wait keeps polling through the same brief 403 and sends one DELETE.
func (f *createPollFixture) checkDeleteWait(t *testing.T, run *protocolRun, got applied) {
	t.Helper()
	f.ordinaryRead = false
	destroyed := run.destroy(got.state, got.private)
	if errs := diagnosticErrors(destroyed.diags); len(errs) != 0 || f.deletes != 1 || f.deleteReads != f.test.deleteForbidden+1 {
		t.Fatalf("destroy errors = %v, deletes = %d, reads after the delete = %d", errs, f.deletes, f.deleteReads)
	}
}
