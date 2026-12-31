package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// widget is a made-up body, so these tests are about the module and not about
// any one kind's policy. The kinds' own tables are pinned in
// settle_states_internal_test.go.
type widget struct {
	state  *string
	reason string
	ready  bool
	broken error
}

func widgetIn(state string) widget { return widget{state: &state} }

var widgets = stateKind[widget]{
	name: "widget", subject: "this widget",
	state: func(w widget) (string, bool) {
		if w.state == nil {
			return "", false
		}
		return *w.state, true
	},
	detail: func(w widget) string { return stateDetail(nil, w.reason) },
	ready:  func(w widget) (bool, error) { return w.ready, w.broken },
	settle: stateTable{
		missing: stateRule{verdict: settled},
		states: map[string]stateRule{
			"active":   {verdict: settledOnceReady},
			"creating": {verdict: keepWaiting},
			"wobbly":   {verdict: failsProvisionally, detail: true},
			"failed":   {verdict: failsTerminally, detail: true},
			"deleted":  {verdict: failsTerminally},
			"active!":  {verdict: failsTerminally, says: afterDelete, detail: true},
		},
	},
}

func TestDecideReadsTheTable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		body widget
		want verdict
		says string
	}{
		{"no state takes the missing rule", widget{}, settled, ""},
		{"an empty state is a state, not a missing one", widgetIn(""), unrecognised,
			unknownStateError("widget", "").Error()},
		{"a state the table leaves out", widgetIn("quiescing"), unrecognised,
			unknownStateError("widget", "quiescing").Error()},
		{"waiting", widgetIn("creating"), keepWaiting, ""},
		{"a failure names the subject and adds the detail",
			widget{state: widgetIn("failed").state, reason: "INTERNAL"}, failsTerminally,
			"the platform reports this widget as failed: reason INTERNAL"},
		{"a failure without detail leaves it off",
			widget{state: widgetIn("deleted").state, reason: "INTERNAL"}, failsTerminally,
			"the platform reports this widget as deleted"},
		{"a provisional failure", widgetIn("wobbly"), failsProvisionally,
			"the platform reports this widget as wobbly"},
		{"a rule's own wording", widgetIn("active!"), failsTerminally,
			`the platform reports this widget as "active!" after the delete was accepted`},
		{"ready", widget{state: widgetIn("active").state, ready: true}, settled, ""},
		{"not ready yet", widgetIn("active"), keepWaiting, ""},
		{"a ready check that fails", widget{state: widgetIn("active").state, broken: errors.New("no")},
			failsTerminally, "no"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := widgets.decide(widgets.settle, tt.body)
			if got != tt.want {
				t.Errorf("verdict = %d, want %d", got, tt.want)
			}
			says := ""
			if err != nil {
				says = err.Error()
			}
			if says != tt.says {
				t.Errorf("error = %q, want %q", says, tt.says)
			}
		})
	}
}

// reads serves one body after another and then repeats the last. A nil body
// is the service's 404 for a missing widget.
func reads(bodies ...*widget) stateRead[widget] {
	n := 0
	return func(context.Context) (*widget, *http.Response, []byte, error) {
		b := bodies[min(n, len(bodies)-1)]
		n++
		if b == nil {
			return nil, &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{}},
				[]byte(`{"error":{"code":404,"message":"not found"}}`), nil
		}
		return b, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil, nil
	}
}

var quickWait = waitConfig{Timeout: time.Second, Interval: time.Microsecond}

// noOutageWait is quickWait for a destroy that reports an outage at once.
var noOutageWait = waitConfig{Timeout: time.Second, Interval: time.Microsecond, OutageLimit: time.Nanosecond}

func TestAwaitSettledPollsUntilTheTableSaysDone(t *testing.T) {
	t.Parallel()
	creating, active := widgetIn("creating"), widget{state: widgetIn("active").state, ready: true}
	if err := widgets.awaitSettled(context.Background(), quickWait, "the widget",
		reads(&creating, &creating, &active)); err != nil {
		t.Fatalf("awaitSettled: %v", err)
	}
}

// A settle has nothing to wait for once the resource is gone.
func TestAwaitSettledReportsAMissingResource(t *testing.T) {
	t.Parallel()
	err := widgets.awaitSettled(context.Background(), quickWait, "the widget", reads(nil))
	if err == nil || !strings.HasPrefix(err.Error(), "reading the widget while waiting: ") {
		t.Fatalf("err = %v, want the failed read", err)
	}
}

func TestAwaitDeletedEndsOnA404(t *testing.T) {
	t.Parallel()
	creating := widgetIn("creating")
	k := widgets
	k.delete = widgets.settle
	calls := 0
	read := reads(&creating, nil)
	counting := func(ctx context.Context) (*widget, *http.Response, []byte, error) {
		calls++
		return read(ctx)
	}
	if err := k.awaitDeleted(context.Background(), quickWait, "the widget", counting); err != nil {
		t.Fatalf("awaitDeleted: %v", err)
	}
	if calls != 2 {
		t.Errorf("awaitDeleted made %d reads, want the deleting read and the 404", calls)
	}
}

// A provisional failure reaches waitFor as one, so it is held for the window
// and a recovery inside it is not reported.
func TestAProvisionalVerdictIsHeldForTheWindow(t *testing.T) {
	t.Parallel()
	wobbly, active := widgetIn("wobbly"), widget{state: widgetIn("active").state, ready: true}
	cfg := quickWait
	cfg.ProvisionalFailureWindow = time.Minute
	if err := widgets.awaitSettled(context.Background(), cfg, "the widget",
		reads(&wobbly, &wobbly, &active)); err != nil {
		t.Fatalf("a recovery inside the window was reported: %v", err)
	}

	cfg.ProvisionalFailureWindow = 0
	err := widgets.awaitSettled(context.Background(), cfg, "the widget", reads(&wobbly))
	if err == nil || !strings.Contains(err.Error(), "and stayed that way for") {
		t.Fatalf("err = %v, want the failure once the window has passed", err)
	}
}

func deletingWidgets() stateKind[widget] {
	k := widgets
	k.resource, k.deleting = "widget", "deleting"
	k.delete = stateTable{states: map[string]stateRule{
		"deleting": {verdict: keepWaiting},
		"failed":   {verdict: failsTerminally, says: afterDelete},
	}}
	return k
}

// answers is a send that answers status with a contract envelope.
func answers(status int, sends *int) func(context.Context) (*http.Response, []byte, error) {
	return func(context.Context) (*http.Response, []byte, error) {
		*sends++
		var body []byte
		if status >= 300 {
			body = []byte(`{"error":{"code":` + strconv.Itoa(status) + `,"message":"no"}}`)
		}
		return &http.Response{StatusCode: status, Header: http.Header{}}, body, nil
	}
}

// A destroy sends the delete, waits for the 404, and reports nothing.
func TestDestroyWaitsForTheDeleteItStarted(t *testing.T) {
	t.Parallel()
	active, deleting := widgetIn("active"), widgetIn("deleting")
	sends, calls := 0, 0
	read := reads(&active, &deleting, nil)
	counting := func(ctx context.Context) (*widget, *http.Response, []byte, error) {
		calls++
		return read(ctx)
	}
	var diags diag.Diagnostics
	k := deletingWidgets()
	got := k.destroyTarget(context.Background(), quickWait, deleteRequest{send: answers(http.StatusAccepted, &sends)},
		k.deleteTarget(deleteIdentity{}, counting), &diags)
	if got != deleteAccepted || sends != 1 || diags.HasError() {
		t.Fatalf("destroy = %d, sends %d, diags %v", got, sends, diags)
	}
	if calls != 3 {
		t.Errorf("destroy made %d reads, want active, deleting and the 404", calls)
	}
}

// A refusal is reported once, and nothing is waited for.
func TestDestroyReportsARefusalWithoutWaiting(t *testing.T) {
	t.Parallel()
	active := widgetIn("active")
	sends := 0
	var diags diag.Diagnostics
	k := deletingWidgets()
	got := k.destroyTarget(context.Background(), quickWait, deleteRequest{send: answers(http.StatusConflict, &sends)},
		k.deleteTarget(deleteIdentity{}, reads(&active)), &diags)
	if got != deleteRefused || sends != 1 || len(diags.Errors()) != 1 {
		t.Fatalf("destroy = %d, sends %d, diags %v", got, sends, diags)
	}
	if summary := diags.Errors()[0].Summary(); strings.Contains(summary, "did not finish deleting") {
		t.Errorf("a refused delete reads as a wait: %q", summary)
	}
}

func TestDestroyJittersRepeatedBusyWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := deletingWidgets()
		k.busy = []string{"updating"}
		cfg := waitConfig{Timeout: 2 * time.Minute, Interval: 20 * time.Second}
		busy, active := widgetIn("updating"), widgetIn("active")
		// Each wait sees the operation finish on the first poll. After the
		// last refusal even the initial read sees active, so stop retrying.
		read := reads(&busy, &active, &busy, &active, &busy, &active, &busy, &active, &active)
		var polls, sends int
		target := k.deleteTarget(deleteIdentity{}, func(ctx context.Context) (*widget, *http.Response, []byte, error) {
			polls++
			return read(ctx)
		})
		ceilings := []time.Duration{0, cfg.Interval, 2 * cfg.Interval, time.Minute}
		last := time.Now()
		jittered := false
		send := func(context.Context) (*http.Response, []byte, error) {
			if sends >= len(ceilings) {
				t.Fatal("resent after an active read")
			}
			pause, limit := time.Since(last), ceilings[sends]
			if pause > limit {
				t.Fatalf("pause before delete %d = %s, want at most %s", sends+1, pause, limit)
			}
			jittered = jittered || (pause > 0 && pause < limit)
			last = time.Now()
			sends++
			body := strings.ReplaceAll(conflictV14(conflictInUse), "req-1", fmt.Sprintf("refusal-%d", sends))
			return answer(http.StatusConflict, "", body), []byte(body), nil
		}
		var diags diag.Diagnostics
		got := k.runDelete(cfg, "delete the widget", target, &diags).start(t.Context(), deleteRequest{path: "/widget", send: send})
		if !jittered || sends != 4 || polls != 9 || got != deleteRefused || !strings.Contains(diagText(diags), "refusal-4") {
			t.Fatalf("jittered=%t sends=%d reads=%d result=%d: %s", jittered, sends, polls, got, diagText(diags))
		}
	})
}

func TestDestroyReturnsDeleteConflictWhenFollowUpReadFails(t *testing.T) {
	t.Parallel()
	active := widgetIn("active")
	calls, sends := 0, 0
	read := func(context.Context) (*widget, *http.Response, []byte, error) {
		calls++
		if calls == 1 {
			return &active, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil, nil
		}
		return nil, &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}},
			[]byte(`{"error":{"code":500,"message":"follow-up read failed"}}`), nil
	}
	target := deletingWidgets().deleteTarget(deleteIdentity{id: "w", uid: heldDeleteUID}, read)
	target.uid = func(widget) string { return heldDeleteUID }
	send := func(ctx context.Context) (*http.Response, []byte, error) {
		resp, raw, err := answers(http.StatusConflict, &sends)(ctx)
		resp.Status = "409 Conflict"
		return resp, raw, err
	}
	var diags diag.Diagnostics
	got := deletingWidgets().runDelete(quickWait, apiCall("delete the widget"), target, &diags).
		start(context.Background(), deleteRequest{path: "/widgets/w", send: send})
	text := diagText(diags)
	if got != deleteRefused || sends != 1 || !strings.Contains(text, "409 Conflict") {
		t.Errorf("follow-up read hid the delete conflict: result=%d sends=%d\n%s", got, sends, text)
	}
	if strings.Contains(text, "follow-up read failed") || strings.Contains(text, "Could not read") {
		t.Errorf("the GET 500 replaced the DELETE conflict: %s", text)
	}
}

func TestStartDeleteRecordsItsTargetPath(t *testing.T) {
	active := widgetIn("active")
	target := deletingWidgets().deleteTarget(deleteIdentity{}, reads(&active))
	srv := newScriptedServer(t, reply{status: http.StatusBadGateway}, reply{status: http.StatusInternalServerError})
	var diags diag.Diagnostics
	got := deletingWidgets().runDelete(quickWait, apiCall("delete the widget"), target, &diags).
		start(context.Background(), deleteRequest{path: "/widgets/w", send: scriptedWidgetSend(t, srv.URL+"/widgets/w")})
	text := diagText(diags)
	if got != deleteFailed || srv.calls() != 2 ||
		!strings.Contains(text, "The platform didn't say whether it took the delete") || !strings.Contains(text, "502 Bad Gateway") {
		t.Errorf("result=%d DELETEs=%d, want failure after two DELETEs with the earlier lost answer:\n%s",
			got, srv.calls(), text)
	}
}

func TestUnansweredDeleteKeepsTransportErrorLead(t *testing.T) {
	ctx := watchDeleteAnswers(context.Background(), "/widgets/w", outageWait{})
	req := httptest.NewRequest(http.MethodDelete, "http://x/widgets/w", nil)
	drop := fmt.Errorf(`Delete "http://x/widgets/w": %w`, io.EOF)
	noteDeleteAnswer(ctx, req, nil, drop)
	var diags diag.Diagnostics
	reportDeleteAnswer(ctx, &diags, "widget", drop, func() { t.Fatal("the lost answer wasn't reported") })
	want := "Could not delete the widget\nThe request did not complete: Delete \"http://x/widgets/w\": EOF\n\n" +
		lostDeleteAdvice("widget") + "\n"
	if got := diagText(diags); got != want {
		t.Errorf("diagnostic text = %q, want %q", got, want)
	}
}

func TestStoppedDeleteRead(t *testing.T) {
	var diags diag.Diagnostics
	addUnansweredDelete(&diags, "widget", resendStopped{answered: "503 Service Unavailable", method: http.MethodDelete,
		path: "/widgets/w", status: http.StatusServiceUnavailable,
		err: fmt.Errorf(`Get "http://x/widgets/w": %w`, io.EOF)})
	want := "Could not delete the widget\n503 Service Unavailable DELETE /widgets/w, " +
		"and the read before sending it again stopped it: Get \"http://x/widgets/w\": EOF\n\n" +
		lostDeleteAdvice("widget") + "\n"
	if got := diagText(diags); got != want {
		t.Errorf("diagnostic text = %q, want %q", got, want)
	}
}

func TestDeleteMintFailure(t *testing.T) {
	var diags diag.Diagnostics
	addUnansweredDelete(&diags, "widget", fmt.Errorf(`Delete "http://x/widgets/w": %w: %w`, k0rdent.ErrTokenMint, io.EOF))
	want := "Could not delete the widget because the provider couldn't get an access token\n" +
		"Delete \"http://x/widgets/w\": mint access token: EOF\n\n" +
		"Check the configured endpoint and try again. If it keeps failing, report the token endpoint error to the platform team.\n"
	if got := diagText(diags); got != want {
		t.Errorf("diagnostic text = %q, want %q", got, want)
	}
}

func TestStoppedDeleteUsesTheCommandThatAskedForIt(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var diags diag.Diagnostics
	run := deletingWidgets().runDelete(quickWait, "", deleteTarget[widget]{}, &diags)
	run.started = time.Now()
	run.reportStoppedBeforeWait(ctx, false)
	text := diagText(diags)
	want := "The destroy stopped before the platform answered it, so the widget may or may not be deleting, " +
		"and it stays in state. " + retryDeleteCommandAdvice
	if got := lastDiagnosticParagraph(text); got != want {
		t.Errorf("stopped-delete advice = %q, want %q", got, want)
	}
}

func TestDestroyKeepsEarlierLostDeleteWhenConflictFollowUpReadFails(t *testing.T) {
	active := widgetIn("active")
	reads := 0
	read := func(context.Context) (*widget, *http.Response, []byte, error) {
		reads++
		if reads <= 2 {
			return &active, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}, nil, nil
		}
		return nil, &http.Response{StatusCode: http.StatusInternalServerError, Header: http.Header{}},
			[]byte(`{"error":{"code":500,"message":"follow-up read failed"}}`), nil
	}
	target := deletingWidgets().deleteTarget(deleteIdentity{id: "w", uid: heldDeleteUID}, read)
	target.uid = func(widget) string { return heldDeleteUID }
	srv := newScriptedServer(t, reply{status: http.StatusBadGateway}, reply{status: http.StatusConflict})
	rt := noWaitRetry(testTransport(t))
	client := &http.Client{Transport: rt}
	send := func(ctx context.Context) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, srv.URL+"/widgets/w", nil)
		if err != nil {
			return nil, nil, err
		}
		resp, err := client.Do(req)
		if resp == nil {
			return nil, nil, err
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw, errors.Join(err, readErr)
	}
	var diags diag.Diagnostics
	got := deletingWidgets().runDelete(quickWait, apiCall("delete the widget"), target, &diags).
		start(context.Background(), deleteRequest{path: "/widgets/w", send: send})
	text := diagText(diags)
	if got != deleteFailed || srv.calls() != 2 || reads != 3 {
		t.Errorf("result=%d DELETEs=%d reads=%d, want failure after two DELETEs and three reads", got, srv.calls(), reads)
	}
	for _, want := range []string{"The platform didn't say whether it took the delete", "502 Bad Gateway"} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
	if got, want := lastDiagnosticParagraph(text), lostDeleteAdvice("widget"); got != want {
		t.Errorf("lost-delete advice = %q, want %q", got, want)
	}
}

// A wait the platform ends is reported in the kind's own words, and its
// advice names the kind's resource in the removed block.
func TestDestroyReportsAFailedDeleteInTheKindsWords(t *testing.T) {
	t.Parallel()
	active, failed := widgetIn("active"), widgetIn("failed")
	sends := 0
	var diags diag.Diagnostics
	k := deletingWidgets()
	k.destroyTarget(context.Background(), quickWait, deleteRequest{send: answers(http.StatusAccepted, &sends)},
		k.deleteTarget(deleteIdentity{}, reads(&active, &failed)), &diags)
	text := diagText(diags)
	for _, want := range []string{"The widget did not finish deleting", deleteRefusedAdvice, ResourceName("widget")} {
		if !strings.Contains(text, want) {
			t.Errorf("diagnostic lacks %q:\n%s", want, text)
		}
	}
}

// A failed delete's `removed` advice names the resource that owns the kind,
// as that resource names itself to Terraform.
func TestEveryKindADestroyReportsNamesItsResource(t *testing.T) {
	for _, k := range []struct {
		kind, suffix string
		owner        resource.Resource
	}{
		{clusterStates.name, clusterStates.resource, newClusterResource()},
		{instanceGroupStates.name, instanceGroupStates.resource, newInstanceGroupResource()},
		{fileStoreStates.name, fileStoreStates.resource, newFileStoreResource()},
		{networkStates.name, networkStates.resource, newNetworkResource()},
		{projectStates.name, projectStates.resource, &projectResource{}},
		{securityGroupStates.name, securityGroupStates.resource, newSecurityGroupResource()},
		{subnetStates.name, subnetStates.resource, newSubnetResource()},
		{vpcPeeringStates.name, vpcPeeringStates.resource, vpcPeeringResourceWith(nil)()},
	} {
		var md resource.MetadataResponse
		k.owner.Metadata(context.Background(), resource.MetadataRequest{}, &md)
		if got := ResourceName(k.suffix); got != md.TypeName {
			t.Errorf("the %s kind names %q, want %q", k.kind, got, md.TypeName)
		}
	}
}

func TestADeleteTargetWithoutAUIDFunctionSkipsTheCompare(t *testing.T) {
	body := widget{}
	target := deleteTarget[widget]{kind: "widget", identity: deleteIdentity{id: "w", uid: heldDeleteUID},
		read: func(context.Context) (*widget, *http.Response, []byte, error) {
			return &body, &http.Response{StatusCode: http.StatusOK}, nil, nil
		}}
	got, gone, err := target.current(t.Context())
	if got == nil || gone || err != nil {
		t.Fatalf("current = %v, %v, %v: want the body read", got, gone, err)
	}
}

func uidKinds() map[string]bool {
	return map[string]bool{
		"instanceGroupStates": instanceGroupStates.uid != nil,
		"securityGroupStates": securityGroupStates.uid != nil,
		"networkStates":       networkStates.uid != nil,
		"subnetStates":        subnetStates.uid != nil,
		"vpcPeeringStates":    vpcPeeringStates.uid != nil,
		"fileStoreStates":     fileStoreStates.uid != nil,
		"vpcStates":           vpcStates.uid != nil,
		"projectStates":       projectStates.uid != nil,
	}
}

var deletesWithoutUID = map[string]bool{}

func TestEveryKindTheSharedDeleteUsesReadsAUID(t *testing.T) {
	found := sharedDeleteKinds(t)
	if len(found) == 0 {
		t.Fatal("the scan found no kind using the shared delete")
	}
	kinds := uidKinds()
	for name, file := range found {
		if readsUID, listed := kinds[name]; !deletesWithoutUID[name] && (!listed || !readsUID) {
			t.Errorf("%s (%s) uses the shared delete but has no uid function, so its UID check would be skipped", name, file)
		}
	}
}

func sharedDeleteKinds(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range kindsUsingDelete(string(raw)) {
			found[name] = f
		}
	}
	return found
}

var (
	deleteCalled = regexp.MustCompile(`(\w+States)\.(?:destroy|deleteTarget)\(`)
	scopedStates = regexp.MustCompile(`states: (\w+States),`)
)

func kindsUsingDelete(src string) []string {
	var names []string
	for _, m := range deleteCalled.FindAllStringSubmatch(src, -1) {
		names = append(names, m[1])
	}
	if strings.Contains(src, ".ops().Delete(") {
		for _, m := range scopedStates.FindAllStringSubmatch(src, -1) {
			names = append(names, m[1])
		}
	}
	return names
}

type scriptedDelete struct {
	status int
	body   string
	drop   bool
}

func answered(status int) scriptedDelete { return scriptedDelete{status: status} }

var (
	dropped = scriptedDelete{drop: true}
	inUse   = scriptedDelete{status: http.StatusConflict, body: `{"error":{"code":409,"message":"conflict",` +
		`"requestId":"req-1","details":[{"reason":"CONFLICT_IN_USE","message":"conflict"}]}}`}
)

type scriptedRead struct {
	status    int
	state     string
	other     bool
	drop      bool
	execution string
}

func readsIn(state string) scriptedRead { return scriptedRead{status: http.StatusOK, state: state} }

func readsRunning(state, execution string) scriptedRead {
	return scriptedRead{status: http.StatusOK, state: state, execution: execution}
}

var (
	readFails    = scriptedRead{status: http.StatusInternalServerError}
	readGone     = scriptedRead{status: http.StatusNotFound}
	readDrops    = scriptedRead{drop: true}
	readsAnother = scriptedRead{status: http.StatusOK, state: "active", other: true}
)

type deleteOutcome int

const (
	deleteSucceeded deleteOutcome = iota
	deleteFoundGone
	deleteFoundAnother
	deleteErred
	deleteMayHaveLanded
)

type lostDeleteWant struct {
	outcome deleteOutcome
	deletes int
	text    string
}

// lostDeleteCase scripts one destroy. pre answers the reads made before the
// last scripted DELETE is sent, final the reads after. Reads past the end of
// a list repeat its last entry. A read with nothing scripted finds the object
// active.
type lostDeleteCase struct {
	name              string
	deletes           []scriptedDelete
	pre               []scriptedRead
	final             []scriptedRead
	onBusy            string
	cancel            int
	advice            string
	heldAdvice        string
	firstLine         string
	exactText         string
	correlationMethod string
	// outage marks answers that stay lost. The destroy reports them at once.
	outage   bool
	want     lostDeleteWant
	heldWant *lostDeleteWant
}

func (c lostDeleteCase) wanted(held bool) lostDeleteWant {
	if held && c.heldWant != nil {
		return *c.heldWant
	}
	return c.want
}

type deleteScript struct {
	mu         sync.Mutex
	deletes    []scriptedDelete
	sent       int
	pre        []scriptedRead
	final      []scriptedRead
	requestIDs map[string]string
}

func newDeleteScript(c lostDeleteCase) *deleteScript {
	return &deleteScript{
		deletes: c.deletes, pre: slices.Clone(c.pre), final: slices.Clone(c.final),
		requestIDs: make(map[string]string),
	}
}

func (s *deleteScript) recordRequest(r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requestIDs[r.Method] = r.Header.Get(k0rdent.ClientRequestIDHeader)
}

func (s *deleteScript) lastRequestID(method string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestIDs[method]
}

func (s *deleteScript) answerDelete(t *testing.T, w http.ResponseWriter) {
	s.mu.Lock()
	next := s.deletes[min(s.sent, len(s.deletes)-1)]
	s.sent++
	s.mu.Unlock()
	switch {
	case next.drop:
		hijackAndClose(t, w)
	case next.body != "":
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(next.status)
		if _, writeErr := io.WriteString(w, next.body); writeErr != nil {
			t.Errorf("writing test response: %v", writeErr)
		}
	case next.status < 300:
		w.WriteHeader(next.status)
	default:
		writeTestError(t, w, next.status, "delete answer")
	}
}

func (s *deleteScript) nextRead() scriptedRead {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := &s.final
	if s.sent < len(s.deletes) {
		list = &s.pre
	}
	if len(*list) == 0 {
		return readsIn("active")
	}
	next := (*list)[0]
	if len(*list) > 1 {
		*list = (*list)[1:]
	}
	return next
}

func (s *deleteScript) sentCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

// lostAnswer says whether a gateway or a dropped connection took the answer
// to any DELETE the destroy sent.
func (s *deleteScript) lostAnswer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.sent {
		next := s.deletes[min(i, len(s.deletes)-1)]
		if next.drop || next.status == http.StatusBadGateway || next.status == http.StatusGatewayTimeout {
			return true
		}
	}
	return false
}

func hijackAndClose(t *testing.T, w http.ResponseWriter) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("the test server can't drop a connection")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func outcomeOf(diags diag.Diagnostics, result deleteStart) deleteOutcome {
	switch {
	case diags.HasError() && strings.Contains(diagText(diags), "didn't say whether it took the delete"):
		return deleteMayHaveLanded
	case diags.HasError():
		return deleteErred
	case diags.WarningsCount() > 0:
		return deleteFoundAnother
	case result == deleteGone:
		return deleteFoundGone
	}
	return deleteSucceeded
}

const retryDeleteCommandAdvice = "Next: run the command that asked for this delete again: `terraform apply` if it came from removing or replacing the resource, otherwise `terraform destroy`. If that command applied a saved plan, make a new plan and apply it."

func lastDiagnosticParagraph(text string) string {
	paragraphs := strings.Split(strings.TrimSuffix(text, "\n"), "\n\n")
	return paragraphs[len(paragraphs)-1]
}

func lostDeleteAdvice(kind string) string {
	return fmt.Sprintf("The platform didn't say whether it took the delete, so the %s may or may not be deleting, "+
		"and the %s stays in state. %s", kind, kind, retryDeleteCommandAdvice)
}

func lostClusterDeleteAdvice(state string) string {
	return fmt.Sprintf("The platform didn't say whether it took the delete, and the cluster still reads `%s` "+
		"under the UID this state holds. %s", state, retryDeleteCommandAdvice)
}

func checkLostDeleteText(t *testing.T, c lostDeleteCase, text string) {
	t.Helper()
	if c.firstLine != "" {
		lines := strings.Split(text, "\n")
		got := ""
		if len(lines) > 1 {
			got = lines[1]
		}
		if got != c.firstLine {
			t.Errorf("first diagnostic line = %q, want %q", got, c.firstLine)
		}
	}
	if c.exactText != "" && text != c.exactText {
		t.Errorf("diagnostic text = %q, want %q", text, c.exactText)
	}
}

func checkLostDelete(t *testing.T, c lostDeleteCase, kind string, held bool, s *deleteScript, got deleteOutcome, text string) {
	t.Helper()
	want := c.wanted(held)
	if c.correlationMethod != "" {
		id := s.lastRequestID(c.correlationMethod)
		if id == "" {
			t.Fatalf("no operation ID sent with %s", c.correlationMethod)
		}
		c.exactText = strings.ReplaceAll(c.exactText, "<operation-id>", id)
		want.text = strings.ReplaceAll(want.text, "<operation-id>", id)
	}
	checkLostDeleteText(t, c, text)
	sent := s.sentCount()
	if got != want.outcome || sent != want.deletes {
		t.Fatalf("outcome %d after %d DELETEs, want %d after %d:\n%s", got, sent, want.outcome, want.deletes, text)
	}
	lost := s.lostAnswer()
	switch {
	case lost && got == deleteErred:
		t.Fatalf("a DELETE answer was lost, but the error doesn't say the delete may have landed:\n%s", text)
	case !lost && got == deleteMayHaveLanded:
		t.Fatalf("no DELETE answer was lost, but the error says the delete may have landed:\n%s", text)
	case got == deleteMayHaveLanded:
		wantAdvice := c.advice
		if held && c.heldAdvice != "" {
			wantAdvice = c.heldAdvice
		}
		if wantAdvice == "" {
			wantAdvice = lostDeleteAdvice(kind)
		}
		if gotAdvice := lastDiagnosticParagraph(text); gotAdvice != wantAdvice {
			t.Errorf("lost-delete advice = %q, want %q", gotAdvice, wantAdvice)
		}
	case text != want.text:
		t.Errorf("wording changed:\n%q\nwant:\n%q", text, want.text)
	}
}

func TestOnlyTheTargetDeleteCounts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   bool
	}{
		{name: "GET", method: http.MethodGet, path: "/widgets/other"},
		{name: "POST", method: http.MethodPost, path: "/widgets/w"},
		{name: "target DELETE", method: http.MethodDelete, path: "/widgets/w", want: true},
		{name: "another object's DELETE", method: http.MethodDelete, path: "/widgets/other"},
		{name: "child path DELETE", method: http.MethodDelete, path: "/widgets/w/x"},
		{name: "same-prefix sibling DELETE", method: http.MethodDelete, path: "/widgets/w2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := watchDeleteAnswers(context.Background(), "/widgets/w", outageWait{})
			req := httptest.NewRequest(tc.method, "http://x"+tc.path, nil)
			noteDeleteAnswer(ctx, req, &http.Response{StatusCode: http.StatusBadGateway, Status: "502 Bad Gateway"}, nil)
			_, lost := lostDeleteAnswers(ctx, false)
			if lost != tc.want {
				t.Errorf("lost = %t, want %t", lost, tc.want)
			}
		})
	}
}

func TestLostDeleteAdvice(t *testing.T) {
	t.Parallel()
	for _, c := range []lostDeleteCase{
		{name: "502,409 then failed read", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readFails},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,500", deletes: []scriptedDelete{answered(502), answered(500)},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,drop", deletes: []scriptedDelete{answered(502), dropped},
			firstLine: `The request did not complete: Delete "http://x": EOF; earlier attempts had unknown outcomes: 502 Bad Gateway, EOF, EOF, EOF, EOF, EOF`,
			want:      lostDeleteWant{deleteMayHaveLanded, 7, ""}},
		{name: "drop,500", deletes: []scriptedDelete{dropped, answered(500)},
			correlationMethod: http.MethodDelete,
			exactText:         "Could not delete the widget\n500 Internal Server Error: delete answer; earlier attempts had unknown outcomes: EOF\n\nOperation id: <operation-id> (attempt 2)\n\nRequest id: req-123\n\n" + lostDeleteAdvice("widget") + "\n",
			want:              lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502 forever", deletes: []scriptedDelete{answered(502)},
			want: lostDeleteWant{deleteMayHaveLanded, 7, ""}},
		{name: "502,409 then active (gives up)", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("active")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409 then deleting then gone", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("deleting"), readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "502,409 then gone", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readGone},
			want: lostDeleteWant{deleteFoundGone, 2, ""}},
		{name: "409 alone then failed read", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readFails},
			correlationMethod: http.MethodDelete,
			want:              lostDeleteWant{deleteErred, 1, "Could not delete the widget\nThe platform answered 409 Conflict.\n\ndelete answer\n\nOperation id: <operation-id> (attempt 1)\n\nRequest id: req-123\n"}},
		{name: "502,409 then deleting forever (timeout)", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,202 then deleting forever (timeout)", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "202 then deleting forever (timeout)", deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("deleting")},
			want: lostDeleteWant{deleteErred, 1, "The widget did not finish deleting\ntimed out waiting for the operation to settle: waited 1s for the widget to finish deleting, which is as long as the timeout allows. It was still `deleting` at the last read. The operation may still be running on the platform: the provider never cancels one because it stopped waiting, so read the resource again before assuming it failed. Raise the resource's `timeouts` block, or `operation_timeout` in the provider block, or set K0RDENT_OPERATION_TIMEOUT, if this is normal for your landscape\n\nThe widget stays in state while the platform carries on deleting it. Next: run `terraform destroy` again. It reads the widget first and waits for this same delete rather than sending another. If a delete routinely takes this long, raise `delete` in the resource's `timeouts` block and apply before destroying, since a destroy reads its timeout from state. That doesn't work for a tainted widget: apply replaces it, and the destroy half of that replacement still reads the old timeout. Nor does it work while the platform deletes a widget that never finished creating: that apply is refused, so run `terraform destroy` again instead. For a tainted widget, run the same command again, using a fresh plan if you applied a saved plan.\n"}},
		{name: "202 then wait read drops", deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("deleting"), readDrops},
			want: lostDeleteWant{deleteErred, 1, "The widget did not finish deleting\nGet \"http://x/w\": unexpected EOF\n"}},
		{name: "preread drops", deletes: []scriptedDelete{answered(202)}, pre: []scriptedRead{readDrops},
			want:     lostDeleteWant{deleteErred, 1, "The widget did not finish deleting\nthe platform reports the widget as \"active\", which this provider does not recognise. Either the landscape is running a newer API than this provider was built against, or the value is a typo upstream. Check the resource in the console\n"},
			heldWant: &lostDeleteWant{deleteErred, 0, "Could not read the widget before deleting it\nGet \"http://x/w\": unexpected EOF\n"}},
		{name: "502,409 then another object", deletes: []scriptedDelete{answered(502), answered(409)}, final: []scriptedRead{readsAnother},
			want:     lostDeleteWant{deleteMayHaveLanded, 2, ""},
			heldWant: &lostDeleteWant{deleteFoundAnother, 2, "The widget \"w\" is another widget now\nThis state's widget \"w\" has uid 11111111-1111-4111-8111-111111111111. The platform's widget under that id has uid 22222222-2222-4222-8222-222222222222, so the one this state was for was deleted, and another was created under the same id. The destroy had already sent a delete when it found the other one. The last read didn't show the other one being deleted. The destroy dropped this state's widget and sent nothing more.\n"}},
		{name: "502,409inuse then busy forever", deletes: []scriptedDelete{answered(502), inUse}, final: []scriptedRead{readsIn("updating")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409inuse then busy then failed read", deletes: []scriptedDelete{answered(502), inUse}, final: []scriptedRead{readsIn("updating"), readFails},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "409 alone then active", deletes: []scriptedDelete{answered(409)}, final: []scriptedRead{readsIn("active")},
			correlationMethod: http.MethodDelete,
			want:              lostDeleteWant{deleteErred, 1, "Could not delete the widget\nThe platform answered 409 Conflict.\n\ndelete answer\n\nOperation id: <operation-id> (attempt 1)\n\nRequest id: req-123\n"}},
		{name: "500 alone", deletes: []scriptedDelete{answered(500)},
			correlationMethod: http.MethodDelete,
			want:              lostDeleteWant{deleteErred, 1, "Could not delete the widget\nThe platform answered 500 Internal Server Error.\n\ndelete answer\n\nThe platform returned a server error. Apply again later. If it keeps failing, report it to the platform team with the time of the failure and any operation or request IDs shown below.\n\nOperation id: <operation-id> (attempt 1)\n\nRequest id: req-123\n"}},
		{name: "202 then failed", deletes: []scriptedDelete{answered(202)}, final: []scriptedRead{readsIn("failed")},
			want: lostDeleteWant{deleteErred, 1, "The widget did not finish deleting\nthe platform reports this widget as \"failed\" after the delete was accepted\n\nThe platform ended this delete without deleting it, and the widget stays in state. Next: run `terraform destroy` again, which asks the platform to delete it again.\n\nIf that fails the same way, the platform can't finish deleting it. Pass the details above to whoever runs the landscape. To stop managing the widget until then, without editing state by hand, delete its block from the configuration and add this one, replacing <address> with this resource's address, such as k0rdent_widget.example:\n\n    removed {\n      from = <address>\n      lifecycle {\n        destroy = false\n      }\n    }\n\nThen `terraform apply`. Terraform forgets the widget and leaves it on the platform, and the plan shows that before anything happens. This needs Terraform 1.7 or later.\n"}},
		{name: "502,202 then failed", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("failed")},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502 then confirm read fails", deletes: []scriptedDelete{answered(502), answered(202)}, pre: []scriptedRead{readsIn("active"), readFails},
			want:     lostDeleteWant{deleteMayHaveLanded, 2, ""},
			heldWant: &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
		{name: "drop,409 then failed read", deletes: []scriptedDelete{dropped, answered(409)}, final: []scriptedRead{readFails},
			want: lostDeleteWant{deleteMayHaveLanded, 2, ""}},
		{name: "502,409inuse then busy then another", deletes: []scriptedDelete{answered(502), inUse}, final: []scriptedRead{readsIn("updating"), readsAnother},
			want:     lostDeleteWant{deleteMayHaveLanded, 3, ""},
			heldWant: &lostDeleteWant{deleteFoundAnother, 2, "The widget \"w\" is another widget now\nThis state's widget \"w\" has uid 11111111-1111-4111-8111-111111111111. The platform's widget under that id has uid 22222222-2222-4222-8222-222222222222, so the one this state was for was deleted, and another was created under the same id. The destroy had already sent a delete when it found the other one. The last read didn't show the other one being deleted. The destroy dropped this state's widget and sent nothing more.\n"}},
		{name: "409inuse alone then busy forever", deletes: []scriptedDelete{inUse}, final: []scriptedRead{readsIn("updating")},
			want: lostDeleteWant{deleteErred, 1, "The widget's operation did not finish before the destroy stopped waiting\ntimed out waiting for the operation to settle: waited 1s for the widget to finish its operation before it is deleted, which is as long as the timeout allows. It was still `updating` at the last read. The operation may still be running on the platform: the provider never cancels one because it stopped waiting, so read the resource again before assuming it failed. Raise the resource's `timeouts` block, or `operation_timeout` in the provider block, or set K0RDENT_OPERATION_TIMEOUT, if this is normal for your landscape\n\nThe platform doesn't delete the widget while it's `updating`, so the destroy waited for the operation running on it to finish, and the wait ended first. Nothing was deleted, and the widget stays in state. Next: run `terraform destroy` again, which waits for the same operation and then deletes the widget. If the operation routinely takes this long, raise `delete` in the resource's `timeouts` block and apply before destroying, since a destroy reads its timeout from state. That doesn't work for a tainted widget: apply replaces it, and the destroy half of that replacement still reads the old timeout. Nor does it work while the platform deletes a widget that never finished creating: that apply is refused, so run `terraform destroy` again instead. For a tainted widget, run the same command again, using a fresh plan if you applied a saved plan.\n"}},
		{name: "502,202 then deleting then gone", deletes: []scriptedDelete{answered(502), answered(202)}, final: []scriptedRead{readsIn("deleting"), readGone},
			want: lostDeleteWant{deleteSucceeded, 2, ""}},
		{name: "502 then confirm read deleting then timeout", deletes: []scriptedDelete{answered(502), answered(202)}, pre: []scriptedRead{readsIn("active"), readsIn("deleting")}, final: []scriptedRead{readsIn("deleting")},
			want:     lostDeleteWant{deleteMayHaveLanded, 2, ""},
			heldWant: &lostDeleteWant{deleteMayHaveLanded, 1, ""}},
	} {
		for _, held := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/held UID %t", c.name, held), func(t *testing.T) {
				t.Parallel()
				s := newDeleteScript(c)
				got, text := runScriptedWidgetDestroy(t, s, held)
				checkLostDelete(t, c, "widget", held, s, got, text)
			})
		}
	}
}

func runScriptedWidgetDestroy(t *testing.T, s *deleteScript, held bool) (deleteOutcome, string) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.recordRequest(req)
		s.answerDelete(t, w)
	}))
	t.Cleanup(srv.Close)
	k := deletingWidgets()
	k.busy = []string{"updating"}
	k.uid = func(w widget) string {
		if w.reason == "other" {
			return otherDeleteUID
		}
		return heldDeleteUID
	}
	identity := deleteIdentity{id: "w"}
	if held {
		identity.uid = heldDeleteUID
	}
	var diags diag.Diagnostics
	result := k.destroyTarget(context.Background(), noOutageWait, deleteRequest{send: scriptedWidgetSend(t, srv.URL)},
		k.deleteTarget(identity, s.readWidget), &diags)
	text := strings.ReplaceAll(diagText(diags), srv.URL, "http://x")
	return outcomeOf(diags, result), text
}

func scriptedWidgetSend(t *testing.T, at string) func(context.Context) (*http.Response, []byte, error) {
	client := &http.Client{Transport: noWaitRetry(testTransport(t))}
	return func(ctx context.Context) (*http.Response, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, at, nil)
		if err != nil {
			return nil, nil, err
		}
		resp, err := client.Do(req)
		if resp == nil {
			return nil, nil, err
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, raw, errors.Join(err, readErr)
	}
}

func (s *deleteScript) readWidget(context.Context) (*widget, *http.Response, []byte, error) {
	next := s.nextRead()
	switch {
	case next.drop:
		return nil, nil, nil, &url.Error{Op: "Get", URL: "http://x/w", Err: io.ErrUnexpectedEOF}
	case next.status == http.StatusNotFound:
		return nil, &http.Response{StatusCode: next.status, Header: http.Header{}},
			[]byte(`{"error":{"code":404,"message":"not found"}}`), nil
	case next.status == http.StatusOK:
		body := widgetIn(next.state)
		if next.other {
			body.reason = "other"
		}
		return &body, &http.Response{StatusCode: next.status, Header: http.Header{}}, nil, nil
	}
	return nil, &http.Response{StatusCode: next.status, Header: http.Header{}},
		[]byte(`{"error":{"code":500,"message":"follow-up read failed"}}`), nil
}
