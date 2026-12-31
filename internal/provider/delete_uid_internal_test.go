package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

const (
	noUID          = "none"
	heldDeleteUID  = "11111111-1111-4111-8111-111111111111"
	otherDeleteUID = "22222222-2222-4222-8222-222222222222"
)

type deleteUIDCase struct {
	name, suffix, path, write string
	lists                     string
	holds                     bool
	noAttachments             bool
	identity                  map[string]string
	busy, timeout             string
	staysAfterWrite           bool
}

func deleteUIDCases() []deleteUIDCase {
	const project = "/v1/regions/us-texas-1/projects/demo/"
	object := map[string]string{"id": "object"}
	return []deleteUIDCase{
		{name: "instance group", suffix: instanceGroupResourceSuffix, path: project + "compute/instance-groups/object",
			write: http.MethodDelete, identity: object, busy: "updating"},
		{name: "security group", suffix: securityGroupResourceSuffix, path: project + "networking/security-groups/object",
			write: http.MethodDelete, identity: object, busy: "creating"},
		{name: "network", suffix: networkResourceSuffix, path: project + "networking/networks/object",
			write: http.MethodDelete, identity: object, busy: "creating"},
		{name: "subnet", suffix: subnetResourceSuffix, path: project + "networking/networks/parent/subnets/object",
			write: http.MethodDelete, identity: map[string]string{"id": "object", "network": "parent"}, busy: "creating"},
		{name: "VPC peering", suffix: vpcPeeringResourceSuffix, path: project + "networking/vpcs/parent/peerings/object",
			write: http.MethodDelete, identity: map[string]string{"id": "object", "vpc": "parent"}, busy: "creating"},
		{name: "file store", suffix: fileStoreResourceSuffix, path: project + "storage/file-stores/object",
			write: http.MethodDelete, identity: object, busy: "creating"},
		{name: "VPC security groups", suffix: vpcSecurityGroupsResourceSuffix, path: project + "networking/vpcs/object",
			write: http.MethodPost, identity: map[string]string{"vpc": "object"}, staysAfterWrite: true},
		{name: "project", suffix: projectResourceSuffix, path: "/v1/regions/global/organizations/org-1/projects/object",
			write: http.MethodDelete, identity: map[string]string{"id": "object", "organization_id": "org-1"},
			lists: "/v1/regions/us-texas-1/projects/object/"},
	}
}

func deleteUIDCaseNamed(t *testing.T, name string) deleteUIDCase {
	t.Helper()
	for _, c := range deleteUIDCases() {
		if c.name == name {
			return c
		}
	}
	t.Fatalf("the %s delete fixture is missing", name)
	return deleteUIDCase{}
}

type deleteView struct {
	uid, state string
	fails      bool
	consumers  bool
}

var goneView = deleteView{}

type deleteUIDAPI struct {
	t      *testing.T
	c      deleteUIDCase
	read   func(writes, reads int) deleteView
	answer func(write int) int

	mu                    sync.Mutex
	writes, reads, others int
}

func (a *deleteUIDAPI) serve() *httptest.Server {
	api := httptest.NewServer(a.handler())
	a.t.Cleanup(api.Close)
	return api
}

func (a *deleteUIDAPI) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/regions/global/auth/token", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
	})
	mux.HandleFunc("GET "+a.c.path, a.serveRead)
	mux.HandleFunc(a.c.write+" "+a.c.path, a.serveWrite)
	if a.c.suffix == securityGroupResourceSuffix {
		mux.HandleFunc("GET "+a.c.path+"/attachments", func(w http.ResponseWriter, _ *http.Request) {
			attachments := []any{}
			if !a.c.noAttachments {
				attachments = append(attachments, map[string]any{"kind": "cluster", "id": "c1", "state": "active"})
			}
			writeJSON(w, map[string]any{"attachments": attachments})
		})
	}
	if a.c.lists != "" {
		mux.HandleFunc("GET "+a.c.lists, a.serveList)
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			a.mu.Lock()
			a.others++
			a.mu.Unlock()
		}
		writeTestError(a.t, w, http.StatusBadRequest, "this test serves only the object")
	})
	return mux
}

func (a *deleteUIDAPI) serveRead(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	a.reads++
	view := a.read(a.writes, a.reads)
	a.mu.Unlock()
	if view.fails {
		writeTestError(a.t, w, http.StatusInternalServerError, "the read failed")
		return
	}
	if view.uid == "" {
		writeTestError(a.t, w, http.StatusNotFound, "not found")
		return
	}
	body := deleteObjectBody(view)
	if a.c.suffix == vpcSecurityGroupsResourceSuffix {
		body["securityGroups"] = []string{"held-group"}
	}
	writeJSON(w, body)
}

func (a *deleteUIDAPI) serveWrite(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	a.writes++
	status := a.answer(a.writes)
	a.mu.Unlock()
	switch {
	case status == 0:
		dropDeleteResponse(a.t, w)
	case status == http.StatusConflict:
		writeTestJSON(a.t, w, status, map[string]any{"error": map[string]any{
			"code": 409, "status": "CONFLICT", "message": "not in a state that accepts this change",
			"details": []any{map[string]any{"reason": "CONFLICT_IN_USE"}},
		}})
	case status >= 300:
		writeTestError(a.t, w, status, "no answer")
	default:
		writeTestJSON(a.t, w, status, deleteObjectBody(deleteView{uid: heldDeleteUID, state: "deleting"}))
	}
}

func (a *deleteUIDAPI) serveList(w http.ResponseWriter, _ *http.Request) {
	items := []any{}
	if a.c.holds {
		items = append(items, map[string]any{"id": "theirs", "uid": otherDeleteUID, "state": "active"})
	}
	body := map[string]any{}
	for _, key := range []string{"clusters", "instanceGroups", "vpcs", "networks", "securityGroups", "fileStores"} {
		body[key] = items
	}
	body["totalCount"] = len(items)
	writeJSON(w, body)
}

func deleteObjectBody(view deleteView) map[string]any {
	body := map[string]any{"id": "object", "uid": view.uid, "state": view.state, "status": view.state, "type": "evpn",
		"evpn": map[string]any{"type": "l3vpn"}, "securityGroups": []any{}, "capacityGiB": 100}
	if view.consumers {
		body["consumers"] = []any{map[string]any{"ref": "group-1", "type": "instanceGroup"}}
	}
	if view.uid == noUID {
		delete(body, "uid")
	}
	return body
}

func dropDeleteResponse(t *testing.T, w http.ResponseWriter) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Errorf("hijack the write to drop it: %v", err)
		return
	}
	_ = conn.Close()
}

func (a *deleteUIDAPI) counts() (writes, others int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.writes, a.others
}

type deleteRun struct {
	resp *tfprotov6.ApplyResourceChangeResponse
	api  *deleteUIDAPI
	kept bool
}

func (c deleteUIDCase) destroy(t *testing.T, read func(writes, reads int) deleteView, answer func(int) int) deleteRun {
	t.Helper()
	api := &deleteUIDAPI{t: t, c: c, read: read, answer: answer}
	server, schemas := deleteUIDServer(t, api.serve().URL, cmp.Or(c.timeout, "3s"))
	return c.destroyThrough(t, api, server, schemas)
}

// destroyInBubble is destroy for a synctest bubble. The API answers in
// process, behind the provider's own retry layer, so the backoffs between
// deletes run on the bubble's clock and a slow machine can't use up the
// destroy's timeout.
func (c deleteUIDCase) destroyInBubble(t *testing.T, read func(writes, reads int) deleteView, answer func(int) int) deleteRun {
	t.Helper()
	api := &deleteUIDAPI{t: t, c: c, read: read, answer: answer}
	configured := &protocolHandlerProvider{t: t, handler: api.handler(), resends: true,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}}
	// The two backoffs can add up to 3s.
	server, schemas := configuredDeleteServer(t, configured, "http://127.0.0.1", cmp.Or(c.timeout, "1m"))
	return c.destroyThrough(t, api, server, schemas)
}

func (c deleteUIDCase) destroyThrough(t *testing.T, api *deleteUIDAPI, server tfprotov6.ProviderServer,
	schemas *tfprotov6.GetProviderSchemaResponse,
) deleteRun {
	t.Helper()
	private, err := json.Marshal(map[string][]byte{"uid": []byte(`"` + heldDeleteUID + `"`)})
	if err != nil {
		t.Fatal(err)
	}
	identity := map[string]string{"region": "us-texas-1", "project": "demo"}
	maps.Copy(identity, c.identity)
	typeName := ResourceName(c.suffix)
	deleted, _ := applyProtocolDelete(t, server, schemas, typeName, identity, private)
	run := deleteRun{resp: deleted, api: api}
	if deleted.NewState != nil {
		state, err := deleted.NewState.Unmarshal(schemas.ResourceSchemas[typeName].ValueType())
		if err != nil {
			t.Fatal(err)
		}
		run.kept = !state.IsNull()
	}
	return run
}

func deleteUIDServer(t *testing.T, api, timeout string) (tfprotov6.ProviderServer, *tfprotov6.GetProviderSchemaResponse) {
	t.Helper()
	return configuredDeleteServer(t, &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))}, api, timeout)
}

func configuredDeleteServer(t *testing.T, p provider.Provider, api, timeout string) (tfprotov6.ProviderServer, *tfprotov6.GetProviderSchemaResponse) {
	t.Helper()
	server, err := providerserver.NewProtocol6WithError(p)()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := server.GetProviderSchema(t.Context(), &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	config := nullObjectWith(t, schemas.Provider.ValueType(), map[string]string{
		"endpoint": api, "region": "us-texas-1", "project": "demo", "poll_interval": "5ms", "operation_timeout": timeout,
	})
	configured, err := server.ConfigureProvider(t.Context(), &tfprotov6.ConfigureProviderRequest{Config: config})
	if err != nil || len(diagnosticErrors(configured.Diagnostics)) > 0 {
		t.Fatalf("configure: %v %v", err, diagnosticErrors(configured.Diagnostics))
	}
	return server, schemas
}

func (r deleteRun) checkLeftForAnother(t *testing.T, wantWrites int) {
	t.Helper()
	if errs := diagnosticErrors(r.resp.Diagnostics); len(errs) != 0 {
		t.Errorf("the destroy must finish with a warning, got errors %v", errs)
	}
	var warnings []string
	for _, d := range r.resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityWarning {
			warnings = append(warnings, d.Summary+": "+d.Detail)
		}
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "is another") || !strings.Contains(warnings[0], otherDeleteUID) {
		t.Errorf("the destroy must warn once that another object holds the id, got %q", warnings)
	}
	if writes, others := r.api.counts(); writes != wantWrites || others != 0 {
		t.Errorf("%d writes to the object and %d other writes, want %d and none", writes, others, wantWrites)
	}
	if r.kept {
		t.Error("the destroy kept the resource in state")
	}
}

func (r deleteRun) checkKeptSaying(t *testing.T, wantWrites int, wants ...string) {
	t.Helper()
	errs := strings.Join(diagnosticErrors(r.resp.Diagnostics), "\n")
	for _, want := range wants {
		if !strings.Contains(errs, want) {
			t.Errorf("the error must say %q, got %q", want, errs)
		}
	}
	if writes, _ := r.api.counts(); writes != wantWrites || !r.kept {
		t.Errorf("%d writes, kept %v: want %d and the resource kept", writes, r.kept, wantWrites)
	}
}

func (r deleteRun) checkDestroyed(t *testing.T, wantWrites int) {
	t.Helper()
	if errs := diagnosticErrors(r.resp.Diagnostics); len(errs) != 0 {
		t.Fatalf("the destroy of the object state holds failed: %v", errs)
	}
	if writes, others := r.api.counts(); writes != wantWrites || others != 0 {
		t.Errorf("%d writes to the object and %d other writes, want %d and none", writes, others, wantWrites)
	}
	if r.kept {
		t.Error("the destroy kept the resource in state")
	}
}

func always(status int) func(int) int { return func(int) int { return status } }

func firstThen(first, rest int) func(int) int {
	return func(n int) int {
		if n == 1 {
			return first
		}
		return rest
	}
}

func heldUntilWritten(after deleteView) func(writes, reads int) deleteView {
	return func(writes, _ int) deleteView {
		if writes == 0 {
			return deleteView{uid: heldDeleteUID, state: "active"}
		}
		return after
	}
}

func TestADestroySendsNothingToAnotherObjectUnderTheID(t *testing.T) {
	for _, c := range deleteUIDCases() {
		t.Run(c.name, func(t *testing.T) {
			other := func(int, int) deleteView { return deleteView{uid: otherDeleteUID, state: "active"} }
			c.destroy(t, other, always(http.StatusAccepted)).checkLeftForAnother(t, 0)
		})
	}
}

func TestADestroyDeletesTheObjectStateHolds(t *testing.T) {
	for _, c := range deleteUIDCases() {
		t.Run(c.name, func(t *testing.T) {
			after := goneView
			if c.staysAfterWrite {
				after = deleteView{uid: heldDeleteUID, state: "active"}
			}
			c.destroy(t, heldUntilWritten(after), always(http.StatusAccepted)).checkDestroyed(t, 1)
		})
	}
}

func TestADestroyTreatsAReplacementAfterAcceptedDeleteAsGone(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			after := deleteView{uid: otherDeleteUID, state: "active"}
			c.destroy(t, heldUntilWritten(after), always(http.StatusAccepted)).checkDestroyed(t, 1)
		})
	}
}

func TestADestroyAfterAcceptedDeleteStillChecksReads(t *testing.T) {
	tests := []struct {
		name string
		read deleteView
		want string
	}{
		{name: "missing UID", read: deleteView{uid: noUID, state: "active"}, want: "waiting for deletion"},
		{name: "failed read", read: deleteView{fails: true}, want: "the read failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := deleteUIDCaseNamed(t, "project")
			run := c.destroy(t, heldUntilWritten(tt.read), always(http.StatusAccepted))
			run.checkKeptSaying(t, 1, tt.want)
			if tt.name == "missing UID" {
				run.checkKeptSaying(t, 1, "came back without a uid")
				if strings.Contains(strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n"), "before deleting") {
					t.Errorf("the error reports a pre-delete phase after acceptance: %v", diagnosticErrors(run.resp.Diagnostics))
				}
			}
		})
	}
}

func TestADestroyAlreadyUnderWayUsesPhaseNeutralDiagnostics(t *testing.T) {
	c := deleteUIDCases()[0]
	read := func(_, reads int) deleteView {
		if reads == 1 {
			return deleteView{uid: heldDeleteUID, state: "deleting"}
		}
		return deleteView{uid: noUID, state: "deleting"}
	}
	run := c.destroy(t, read, always(http.StatusAccepted))
	run.checkKeptSaying(t, 0, "waiting for deletion")
	if text := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n"); strings.Contains(text, "delete was accepted") || strings.Contains(text, "before deleting") {
		t.Errorf("a zero-write wait claims a delete phase from this run: %s", text)
	}
}

func TestADestroyChecksTheUIDBeforeEachResend(t *testing.T) {
	t.Parallel()
	another := deleteView{uid: otherDeleteUID, state: "active"}
	resends := []struct {
		name  string
		first int
	}{
		{"after a 503", http.StatusServiceUnavailable},
		{"after a gateway timeout", http.StatusGatewayTimeout},
		{"after a dropped connection", 0},
		{"after a refusal while in use", http.StatusConflict},
	}
	for _, c := range deleteUIDCases() {
		for _, r := range resends {
			if c.write != http.MethodDelete && r.first != http.StatusConflict {
				continue
			}
			t.Run(c.name+" "+r.name, func(t *testing.T) {
				t.Parallel()
				c.destroy(t, heldUntilWritten(another), firstThen(r.first, http.StatusAccepted)).checkLeftForAnother(t, 1)
			})
		}
	}
}

func TestADestroyChecksTheUIDWhileItWaitsToDelete(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.busy == "" {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			read := func(_, reads int) deleteView {
				if reads == 1 {
					return deleteView{uid: heldDeleteUID, state: c.busy}
				}
				return deleteView{uid: otherDeleteUID, state: "active"}
			}
			c.destroy(t, read, always(http.StatusAccepted)).checkLeftForAnother(t, 0)
		})
	}
}

func TestADestroyAsksAgainAfterAnUnansweredDelete(t *testing.T) {
	t.Parallel()
	afters := []struct {
		name       string
		after      deleteView
		wantWrites int
	}{
		{"which the platform took", deleteView{uid: heldDeleteUID, state: "deleting"}, 1},
		{"which the platform lost", deleteView{uid: heldDeleteUID, state: "active"}, 2},
	}
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		for _, a := range afters {
			t.Run(c.name+" "+a.name, func(t *testing.T) {
				t.Parallel()
				read := func(writes, _ int) deleteView {
					switch {
					case writes == 0:
						return deleteView{uid: heldDeleteUID, state: "active"}
					case writes == a.wantWrites && a.wantWrites > 1:
						return goneView
					}
					return a.after
				}
				c.destroy(t, settlesAfterAWhile(read), firstThen(http.StatusGatewayTimeout, http.StatusAccepted)).checkDestroyed(t, a.wantWrites)
			})
		}
	}
}

func settlesAfterAWhile(read func(writes, reads int) deleteView) func(writes, reads int) deleteView {
	var sinceWrite, lastWrites int
	return func(writes, reads int) deleteView {
		if writes != lastWrites {
			lastWrites, sinceWrite = writes, 0
		}
		sinceWrite++
		view := read(writes, reads)
		if view.state == "deleting" && sinceWrite > 1 {
			return goneView
		}
		return view
	}
}

func TestAFileStoreDestroyDetachesNothingFromAnotherStore(t *testing.T) {
	var c deleteUIDCase
	for _, each := range deleteUIDCases() {
		if each.suffix == fileStoreResourceSuffix {
			c = each
		}
	}
	read := func(_, reads int) deleteView {
		if reads == 1 {
			return deleteView{uid: heldDeleteUID, state: "active", consumers: true}
		}
		return deleteView{uid: otherDeleteUID, state: "active", consumers: true}
	}
	c.destroy(t, read, always(http.StatusAccepted)).checkLeftForAnother(t, 0)
}

func TestAFileStoreDestroyWarnsOfUnlistedConsumersWhenItDetachesThem(t *testing.T) {
	var c deleteUIDCase
	for _, each := range deleteUIDCases() {
		if each.suffix == fileStoreResourceSuffix {
			c = each
		}
	}
	c.write = http.MethodPatch
	read := func(writes, _ int) deleteView {
		return deleteView{uid: heldDeleteUID, state: "active", consumers: writes == 0}
	}
	run := c.destroy(t, read, always(http.StatusOK))
	var warned bool
	for _, d := range run.resp.Diagnostics {
		warned = warned || strings.Contains(d.Summary, "Detaching consumers this configuration did not list")
	}
	if writes, _ := run.api.counts(); writes != 1 || !warned {
		t.Errorf("%d detach writes, warned %v: want the detach sent once and its warning", writes, warned)
	}
}

func TestADestroySurvivesARunOfLostAnswers(t *testing.T) {
	lost := []int{http.StatusBadGateway, http.StatusGatewayTimeout, 0, http.StatusBadGateway}
	answer := func(n int) int {
		if n <= len(lost) {
			return lost[n-1]
		}
		return http.StatusAccepted
	}
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			c.timeout = "120s"
			read := func(writes, _ int) deleteView {
				if writes <= len(lost) {
					return deleteView{uid: heldDeleteUID, state: "active"}
				}
				return goneView
			}
			c.destroy(t, read, answer).checkDestroyed(t, len(lost)+1)
		})
	}
}

func TestADestroyThatNeverHearsBackSaysToRunItAgain(t *testing.T) {
	t.Parallel()
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			run := c.destroy(t, heldUntilWritten(deleteView{uid: heldDeleteUID, state: "active"}), always(http.StatusBadGateway))
			errs := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n")
			if !strings.Contains(errs, "didn't say whether it took the delete") || !strings.Contains(errs, "502") || !run.kept {
				t.Errorf("want the did-it-take advice with the 502 and the resource kept, got kept %v, %q", run.kept, errs)
			}
		})
	}
}

func TestADestroyReportsAnEarlierLostDeleteAtTheTargetPath(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			read := heldUntilWritten(deleteView{uid: heldDeleteUID, state: "active"})
			run := c.destroy(t, read, firstThen(http.StatusBadGateway, http.StatusInternalServerError))
			run.checkKeptSaying(t, 2, "didn't say whether it took the delete", "502 Bad Gateway", "500 Internal Server Error")
		})
	}
}

func TestADestroyWhoseReadFailsAfterALostAnswerSaysBoth(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			read := heldUntilWritten(deleteView{fails: true})
			run := c.destroy(t, read, firstThen(http.StatusBadGateway, http.StatusAccepted))
			errs := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n")
			for _, want := range []string{"502 Bad Gateway", "the read failed", "didn't say whether it took the delete"} {
				if !strings.Contains(errs, want) {
					t.Errorf("the error must say %q, got %q", want, errs)
				}
			}
			if writes, _ := run.api.counts(); writes != 1 || !run.kept {
				t.Errorf("%d writes, kept %v: want one write and the resource kept", writes, run.kept)
			}
		})
	}
}

func TestADestroyStoppedAfterA429SaysNothingWasDeleted(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			run := c.destroy(t, heldUntilWritten(deleteView{fails: true}), firstThen(http.StatusTooManyRequests, http.StatusAccepted))
			run.checkKeptSaying(t, 1, "before running it", "so nothing was deleted", "429", "the read failed")
			text := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n")
			wantAdvice := fmt.Sprintf("The platform turned the delete away with 429 Too Many Requests before running it, "+
				"and the read before sending it again failed, so nothing was deleted, and the %s stays in state. %s",
				c.name, retryDeleteCommandAdvice)
			if got := lastDiagnosticParagraph(text); got != wantAdvice {
				t.Errorf("stopped-delete advice = %q, want %q", got, wantAdvice)
			}
			if strings.Contains(text, "didn't say whether it took the delete") {
				t.Error("a 429 means the delete never ran, but the error says it may have")
			}
		})
	}
}

func TestADestroyKeepsEarlierLostAnswerBefore429(t *testing.T) {
	c := deleteUIDCases()[0]
	read := func(writes, _ int) deleteView {
		if writes == 2 {
			return deleteView{fails: true}
		}
		return deleteView{uid: heldDeleteUID, state: "active"}
	}
	synctest.Test(t, func(t *testing.T) {
		run := c.destroyInBubble(t, read, firstThen(http.StatusBadGateway, http.StatusTooManyRequests))
		run.checkKeptSaying(t, 2, "502 Bad Gateway", "429 Too Many Requests", "the read failed")
		if text := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n"); strings.Contains(text, "so nothing was deleted") {
			t.Errorf("an earlier lost 502 was erased by the later 429: %s", text)
		}
	})
}

func TestADestroyReports429WhenConfirmationIsCancelled(t *testing.T) {
	active := widgetIn("active")
	k := deletingWidgets()
	target := k.deleteTarget(deleteIdentity{}, reads(&active))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	send := func(context.Context) (*http.Response, []byte, error) {
		return nil, nil, resendStopped{answered: "the platform answered 429 Too Many Requests to", method: http.MethodDelete,
			path: "/widget", status: http.StatusTooManyRequests, err: context.Canceled}
	}
	var diags diag.Diagnostics
	got := k.runDelete(quickWait, apiCall("delete the widget"), target, &diags).start(ctx, deleteRequest{path: "/widget", send: send})
	text := diagText(diags)
	if got != deleteFailed || !strings.Contains(text, "429 Too Many Requests") || !strings.Contains(text, "before running it") {
		t.Errorf("known 429 refusal was replaced by generic cancellation: result=%d\n%s", got, text)
	}
}

func TestADestroyStoppedAfterA429KeepsEarlierGatewayUncertainty(t *testing.T) {
	t.Parallel()
	for _, c := range deleteUIDCases() {
		if c.write != http.MethodDelete {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			read := func(writes, _ int) deleteView {
				if writes < 2 {
					return deleteView{uid: heldDeleteUID, state: "active"}
				}
				return deleteView{fails: true}
			}
			answer := func(write int) int {
				if write == 1 {
					return http.StatusGatewayTimeout
				}
				return http.StatusTooManyRequests
			}
			synctest.Test(t, func(t *testing.T) {
				run := c.destroyInBubble(t, read, answer)
				run.checkKeptSaying(t, 2, "cannot say whether anything was deleted", "the read failed")
				if strings.Contains(strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n"), "so nothing was deleted") {
					t.Error("the final 429 erased the earlier 504's uncertainty")
				}
			})
		})
	}
}

func TestADestroyOfAnObjectWithoutAUIDSaysHowToGoOn(t *testing.T) {
	for _, c := range deleteUIDCases() {
		t.Run(c.name, func(t *testing.T) {
			noneRead := func(int, int) deleteView { return deleteView{uid: noUID, state: "active"} }
			run := c.destroy(t, noneRead, always(http.StatusAccepted))
			errs := strings.Join(diagnosticErrors(run.resp.Diagnostics), "\n")
			want := []string{"came back without a uid", "terraform state rm", "Next: run `terraform destroy` again"}
			if c.write != http.MethodDelete {
				want = append(want, "before returning it to its default security group")
			}
			for _, w := range want {
				if !strings.Contains(errs, w) {
					t.Errorf("the error must say %q, got %q", w, errs)
				}
			}
			if writes, others := run.api.counts(); writes != 0 || others != 0 || !run.kept {
				t.Errorf("%d writes, %d others, kept %v: want nothing sent and the resource kept", writes, others, run.kept)
			}
		})
	}
}

func TestLostUIDNamesRetryCommand(t *testing.T) {
	var diags diag.Diagnostics
	anotherObject{kind: "widget", id: "w", held: heldDeleteUID, afterDelete: true}.report(t.Context(), &diags)
	if text := diagText(diags); !strings.Contains(text, "apply` if it came from removing or replacing") ||
		!strings.Contains(text, "make a new plan and apply it") {
		t.Fatalf("missing command guidance for a delete requested by apply:\n%s", text)
	}
}

func TestAVPCBindingDestroyNamesWhatItDropped(t *testing.T) {
	for _, c := range deleteUIDCases() {
		if c.write == http.MethodDelete {
			continue
		}
		other := func(int, int) deleteView { return deleteView{uid: otherDeleteUID, state: "active"} }
		run := c.destroy(t, other, always(http.StatusAccepted))
		if len(run.resp.Diagnostics) != 1 || !strings.Contains(run.resp.Diagnostics[0].Detail, "dropped this binding from state") {
			t.Errorf("want one warning saying the binding was dropped, not the VPC, got %v", run.resp.Diagnostics)
		}
	}
}

func projectDeleteCase(t *testing.T) deleteUIDCase {
	t.Helper()
	for _, c := range deleteUIDCases() {
		if c.suffix == projectResourceSuffix {
			return c
		}
	}
	t.Fatal("no project case")
	return deleteUIDCase{}
}

func swappedAfterFirstRead(_, reads int) deleteView {
	if reads == 1 {
		return deleteView{uid: heldDeleteUID, state: "active"}
	}
	return deleteView{uid: otherDeleteUID, state: "active"}
}

func TestAClusterDestroyChecksTheUIDImmediatelyBeforeDelete(t *testing.T) {
	c := deleteUIDCase{
		suffix:   clusterResourceSuffix,
		path:     "/v1/regions/us-texas-1/projects/demo/compute/clusters/object",
		write:    http.MethodDelete,
		identity: map[string]string{"id": "object"},
	}
	run := c.destroy(t, func(writes, reads int) deleteView {
		if writes != 0 {
			return goneView
		}
		return swappedAfterFirstRead(writes, reads)
	}, always(http.StatusAccepted))
	run.checkLeftForAnother(t, 0)
}

func TestVerifyLiveChecksTheClusterUIDBeforeWriting(t *testing.T) {
	// The normal cluster reader rejects a replacement before verifyLive sees it.
	check := func(uid string) (bool, error) {
		pin := &objectPin{id: "object", uid: heldDeleteUID}
		read := func(context.Context) (*cluster.Observation, *http.Response, []byte, error) {
			raw := fmt.Appendf(nil, `{"id":"object","uid":%q,"state":"active"}`, uid)
			var c cluster.Observation
			err := json.Unmarshal(raw, &c)
			return &c, &http.Response{StatusCode: http.StatusOK}, raw, err
		}
		allowed := false
		err := verifyLive(t.Context(), pin, read, func(cluster.Observation) error {
			allowed = true
			return nil
		})
		return allowed, err
	}

	if allowed, err := check(heldDeleteUID); err != nil || !allowed {
		t.Errorf("matching UID: allowed=%t err=%v, want permission to write", allowed, err)
	}
	allowed, err := check(otherDeleteUID)
	var mismatch pinUIDError
	if !errors.As(err, &mismatch) || allowed {
		t.Errorf("changed UID: allowed=%t err=%v, want pinUIDError without permission to write", allowed, err)
	}
}

func TestAProjectDestroyChecksTheUIDAfterItsHoldingsCheck(t *testing.T) {
	projectDeleteCase(t).destroy(t, swappedAfterFirstRead, always(http.StatusAccepted)).checkLeftForAnother(t, 0)
}

func TestAProjectDestroyGivesNoAdviceAboutAnotherProjectsObjects(t *testing.T) {
	c := projectDeleteCase(t)
	c.holds = true
	c.destroy(t, swappedAfterFirstRead, always(http.StatusAccepted)).checkLeftForAnother(t, 0)
}
