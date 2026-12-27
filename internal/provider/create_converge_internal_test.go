package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/network"
)

// apiIDPattern is the id pattern every create in the contract declares.
var apiIDPattern = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// clusterAPI is a cluster endpoint that keeps what it was sent, answers a
// repeated id with 409 the way the platform does, and lets a test decide what
// each create does to its answer.
type clusterAPI struct {
	t  *testing.T
	mu sync.Mutex
	// tags holds each cluster this API has, by id.
	tags map[string]map[string]string
	// hidden ids read as 404, as a create still in flight would.
	hidden map[string]bool
	// sent is the id of every create, in order.
	sent []string
	// sentTokens is the create token of every request body, in order.
	sentTokens []string
	// answer, when set, decides the nth create's answer once it has been
	// carried out. It returns false to give the ordinary one.
	answer func(n int, id string, w http.ResponseWriter) bool
	// readAnswer, when set, decides each read's answer.
	readAnswer func(http.ResponseWriter) bool
	// readsFail makes every read answer 500.
	readsFail bool
}

func newClusterAPI(t *testing.T) *clusterAPI {
	return &clusterAPI{t: t, tags: map[string]map[string]string{}, hidden: map[string]bool{}}
}

func (a *clusterAPI) serve() *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(a.handle))
	a.t.Cleanup(s.Close)
	return s
}

func (a *clusterAPI) handle(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodPost:
		var body struct {
			ID   string            `json:"id"`
			Tags map[string]string `json:"tags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			a.t.Errorf("read create: %v", err)
		}
		a.sent = append(a.sent, body.ID)
		a.sentTokens = append(a.sentTokens, body.Tags[createTokenTag()])
		if _, exists := a.tags[body.ID]; exists {
			delete(a.hidden, body.ID)
			w.WriteHeader(http.StatusConflict)
			a.write(w, map[string]any{"error": map[string]any{
				"code": 409, "message": "cluster \"" + body.ID + "\" already exists in project",
			}})
			return
		}
		a.tags[body.ID] = body.Tags
		if a.answer != nil && a.answer(len(a.sent), body.ID, w) {
			return
		}
		w.WriteHeader(http.StatusCreated)
		a.write(w, a.cluster(body.ID))
	case http.MethodGet:
		if strings.HasSuffix(r.URL.Path, "/networking/vpcs") {
			a.write(w, map[string]any{"items": []any{}})
			return
		}
		// A cluster made here has no SSH users. readAnswer and readsFail are
		// about the cluster read, not this listing.
		if strings.HasSuffix(r.URL.Path, "/ssh-access") {
			a.write(w, []any{})
			return
		}
		if a.readAnswer != nil && a.readAnswer(w) {
			return
		}
		if a.readsFail {
			w.WriteHeader(http.StatusInternalServerError)
			a.write(w, map[string]any{"error": map[string]any{"code": 500, "message": "read failed"}})
			return
		}
		id := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if _, exists := a.tags[id]; !exists || a.hidden[id] {
			w.WriteHeader(http.StatusNotFound)
			a.write(w, map[string]any{"error": map[string]any{"code": 404, "message": "not found"}})
			return
		}
		a.write(w, a.cluster(id))
	default:
		http.NotFound(w, r)
	}
}

// cluster is an active cluster. It has no uid, so a read does not go on to
// look for its VPC.
func (a *clusterAPI) cluster(id string) map[string]any {
	c := map[string]any{
		"id": id, "clusterType": "/v1/regions/test/compute/cluster-types/test",
		"nodePools": []any{}, "nodeCount": 0, "state": "active", "securityGroups": []any{},
		"selfLink":  "/v1/regions/test/projects/test/compute/clusters/" + id,
		"createdAt": "2026-10-08T00:00:00Z", "updatedAt": "2026-10-08T00:00:00Z",
		"health": map[string]string{"state": "unknown"},
	}
	if tags := a.tags[id]; tags != nil {
		c["uid"] = "00000000-0000-4000-8000-0000000000aa"
		c["tags"] = tags
	}
	return c
}

func (a *clusterAPI) write(w http.ResponseWriter, v any) {
	if err := json.NewEncoder(w).Encode(v); err != nil {
		a.t.Errorf("write: %v", err)
	}
}

// loseAnswer closes the connection without answering, after the platform has
// carried the create out: the lost answer of an interrupted run.
func loseAnswer(t *testing.T, w http.ResponseWriter) bool {
	hj, ok := w.(http.Hijacker)
	if !ok {
		t.Fatal("the test server cannot hijack a connection")
	}
	conn, _, err := hj.Hijack()
	if err != nil {
		t.Fatalf("hijack: %v", err)
	}
	_ = conn.Close()
	return true
}

// createCluster runs Create with the given configured id, empty for none.
// createCluster creates id, under a configured create_token when one is given.
func createCluster(t *testing.T, server *httptest.Server, id string, token ...string) resource.CreateResponse {
	t.Helper()
	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.Wait.Interval = time.Millisecond
	r := withMeta(&clusterResource{}, meta)
	plan := testClusterState(t, id, "/v1/regions/test/compute/cluster-types/test")
	req := resource.CreateRequest{Plan: tfsdk.Plan(plan)}
	for _, tok := range token {
		if d := plan.SetAttribute(context.Background(), path.Root(createTokenAttribute), tok); d.HasError() {
			t.Fatal(d)
		}
		req = resource.CreateRequest{Plan: tfsdk.Plan(plan), Config: tfsdk.Config(plan)}
	}
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: plan.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(context.Background(), req, &resp)
	return resp
}

func stateID(t *testing.T, s tfsdk.State) string {
	t.Helper()
	if s.Raw.IsNull() {
		return ""
	}
	var id types.String
	if d := s.GetAttribute(context.Background(), path.Root("id"), &id); d.HasError() {
		t.Fatalf("read id: %v", d.Errors())
	}
	return id.ValueString()
}

func assertRefusedWithImport(t *testing.T, diags diag.Diagnostics, command string) {
	t.Helper()
	for _, d := range diags.Errors() {
		if strings.Contains(d.Summary(), "already exists") && strings.Contains(d.Detail(), command) {
			return
		}
	}
	t.Errorf("no refusal naming %q in %v", command, diags.Errors())
}

func TestTheTokenIsAddedWithoutTouchingTheUsersTags(t *testing.T) {
	key := createKey{id: "c", token: "t"}
	user := map[string]string{"team": "a"}
	sent := key.tagged(&user)
	if len(user) != 1 {
		t.Errorf("the user's map was changed: %v", user)
	}
	if (*sent)[createTokenTag()] != "t" || (*sent)["team"] != "a" {
		t.Errorf("sent tags = %v", *sent)
	}
	if got := tagAnswerOf(sent).tags; len(got) != 1 || got["team"] != "a" {
		t.Errorf("read back = %v, want only the user's tag", got)
	}
	only := key.tagged(nil)
	if got := tagAnswerOf(only).forDataSource(); !got.IsNull() {
		t.Errorf("a data source reads a token-only map as %v, want no tags", got)
	}
}

// The token is the provider's. A cluster whose only tag is the token reads as
// having none, so a configuration without tags plans clean.
func TestTheTokenNeverReachesState(t *testing.T) {
	ctx := context.Background()
	only := map[string]string{createTokenTag(): "t"}
	both := map[string]string{createTokenTag(): "t", "team": "a"}
	prior := clusterModel{Tags: types.MapNull(types.StringType), NodePool: types.MapNull(clusterNodePoolObjectType())}

	got, d := clusterStateFrom(ctx, k0rdent.Cluster{Id: "c", Tags: only}, prior, defaultTags{})
	if d.HasError() || !got.Tags.IsNull() {
		t.Errorf("tags = %v (%v), want null", got.Tags, d)
	}
	got, d = clusterStateFrom(ctx, k0rdent.Cluster{Id: "c", Tags: both}, prior, defaultTags{})
	if d.HasError() || len(got.Tags.Elements()) != 1 {
		t.Errorf("tags = %v (%v), want only team", got.Tags, d)
	}

	observed := decodeInto[network.Network](t, `{"id":"n","type":"evpn","evpn":{"type":"l3vpn"}}`)
	observed.Tags = &only
	net, d := networkStateFrom(ctx, observed, networkModel{Tags: types.MapNull(types.StringType)}, defaultTags{})
	if d.HasError() || net.ID.ValueString() != "n" || !net.Tags.IsNull() {
		t.Errorf("network tags = %v (%v), want null", net.Tags, d)
	}
}

// The platform carried the create out and the answer never arrived. The
// cluster under the generated id carries this create's token, so it is kept
// and nothing is sent twice.
func TestClusterCreateSendsConfiguredIDAndFreshToken(t *testing.T) {
	api := newClusterAPI(t)
	server := api.serve()
	for i, id := range []string{"cluster-one", "cluster-two"} {
		resp := createCluster(t, server, id)
		if len(api.sent) != i+1 || api.sent[i] != id {
			t.Fatalf("create requests = %v, want one new request for %q", api.sent, id)
		}
		if len(api.sentTokens) != i+1 || api.sentTokens[i] == "" {
			t.Fatalf("create request for %q lacked a token", id)
		}
		if resp.Diagnostics.HasError() {
			t.Fatalf("create %q failed with %v", id, resp.Diagnostics.Errors())
		}
		if got := stateID(t, resp.State); got != id {
			t.Errorf("id in state = %q, want %q", got, id)
		}
	}
	if api.sentTokens[0] == api.sentTokens[1] {
		t.Error("independent creates reused a token")
	}
}

func TestALostCreateAnswerIsReadBackRatherThanSentAgain(t *testing.T) {
	api := newClusterAPI(t)
	api.answer = func(n int, _ string, w http.ResponseWriter) bool { return n == 1 && loseAnswer(t, w) }
	resp := createCluster(t, api.serve(), "")
	if resp.Diagnostics.HasError() {
		t.Fatalf("a lost answer was not recovered: %v", resp.Diagnostics.Errors())
	}
	if len(api.sent) != 1 || len(api.tags) != 1 {
		t.Fatalf("creates sent = %v, clusters = %d, want one of each", api.sent, len(api.tags))
	}
	if got := stateID(t, resp.State); got != api.sent[0] {
		t.Errorf("id in state = %q, want %q", got, api.sent[0])
	}
	if len(resp.Diagnostics.Warnings()) == 0 {
		t.Error("the recovery was not reported")
	}
}

func TestSuppliedTokenClaimWarningStaysUnchanged(t *testing.T) {
	detail := claimWarningForTest(t, createKey{id: "c1", token: "token", durableToken: true})
	want := `The create for cluster "c1" answered 409. Reading it back found it, and its create token matches the one this apply sent, so this apply carries on with it rather than creating another.`
	if detail != want || strings.Contains(detail, "Another state") {
		t.Errorf("supplied-token warning changed:\n%s", detail)
	}
}

func claimWarningForTest(t *testing.T, key createKey) string {
	t.Helper()
	c := convergingCreate{kind: "cluster", key: key}
	var diags diag.Diagnostics
	submission := createSubmission{c: c, diags: diags}
	outcome, _, diags := submission.claim(createLookup{found: true, token: "token", uid: "uid"}, "answered 409", createAnswer{})
	if outcome != createDone || len(diags.Warnings()) != 1 {
		t.Fatalf("claim outcome = %v, diagnostics = %v", outcome, diags)
	}
	return diags.Warnings()[0].Detail()
}

// The answer is lost and the cluster does not read back yet, so the create is
// sent again under the same id and answers 409. The token it carries is this
// create's, so it is adopted, with a configured id as with a generated one.
func TestImportOnlyCreateUsesOnlySameApplyRandomIDProof(t *testing.T) {
	random := createKey{id: "tf-d47545d0fa57e681", generated: true}
	lost := createAnswer{err: errors.New("lost answer")}
	conflict := createAnswer{resp: &http.Response{StatusCode: http.StatusConflict}}
	for _, tc := range []struct {
		name               string
		key                createKey
		answers            []createAnswer
		lookupFirst, adopt bool
	}{
		{"first lost answer", random, []createAnswer{lost}, false, true},
		{"gateway error", random, []createAnswer{{resp: &http.Response{StatusCode: http.StatusBadGateway}}}, false, true},
		{"409 after a lost answer", random, []createAnswer{lost, conflict}, false, true},
		{"409 on first send", random, []createAnswer{conflict}, false, false},
		{"explicit ID even with a generated prefix", createKey{id: random.id}, []createAnswer{lost}, false, false},
		{"derived ID on this apply", createKey{id: random.id, derived: true, durableToken: true}, []createAnswer{lost}, false, false},
		{"derived ID found before send", createKey{id: random.id, derived: true, durableToken: true}, nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) { checkImportOnlyProof(t, tc.key, tc.answers, tc.lookupFirst, tc.adopt) })
	}
}

func checkImportOnlyProof(t *testing.T, key createKey, answers []createAnswer, lookupFirst, adopt bool) {
	sent := 0
	c := convergingCreate{
		key: key, kind: "project", resourceName: ResourceName(projectResourceSuffix),
		requireImport: true, lookupBeforeSend: lookupFirst,
		importID: func(id string) string { return "org/" + id },
		send: func(context.Context) createAnswer {
			if sent >= len(answers) {
				t.Fatal("unexpected create")
			}
			sent++
			return answers[sent-1]
		},
		lookup: func(context.Context, string) createLookup {
			return createLookup{found: sent == len(answers), uid: "created-uid"}
		},
		sleep: func(context.Context, time.Duration) error { return nil },
	}
	outcome, made, ds := c.run(t.Context())
	if adopt {
		if outcome != createDone || !made.claimed || made.uid != "created-uid" || ds.HasError() {
			t.Fatalf("same-apply recovery = %v, %+v, %v", outcome, made, ds)
		}
	} else if outcome != createFailed || !strings.Contains(diagText(ds), "terraform import <address> org/"+key.id) {
		t.Fatalf("create should refuse with import advice: %v, %v", outcome, ds)
	}
	if sent != len(answers) {
		t.Errorf("sent %d creates, want %d", sent, len(answers))
	}
}

func TestA409CarryingThisCreatesTokenIsAdopted(t *testing.T) {
	api := newClusterAPI(t)
	api.answer = func(n int, id string, w http.ResponseWriter) bool {
		if n != 1 {
			return false
		}
		api.hidden[id] = true
		return loseAnswer(t, w)
	}
	resp := createCluster(t, api.serve(), "c1")
	if resp.Diagnostics.HasError() {
		t.Fatalf("a 409 for this create's own cluster was not adopted: %v", resp.Diagnostics.Errors())
	}
	if len(api.sent) != 2 || len(api.tags) != 1 {
		t.Fatalf("creates sent = %v, clusters = %d, want two sends and one cluster", api.sent, len(api.tags))
	}
	if got := stateID(t, resp.State); got != "c1" {
		t.Errorf("id in state = %q, want c1", got)
	}
}

// A cluster with the configured id that this create did not make is not taken
// over. The error says so, quotes the platform and names the import command.
// Only a different token suggests a possible interrupted apply.
func TestA409WithoutThisCreatesTokenIsRefused(t *testing.T) {
	const killed = "A killed process or lost CI runner may have stopped an apply before it saved state"
	for name, tc := range map[string]struct {
		tags      map[string]string
		saysKills bool
	}{
		"no token":            {nil, false},
		"another run's token": {map[string]string{createTokenTag(): "another-run"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			api := newClusterAPI(t)
			api.tags["c1"] = tc.tags
			resp := createCluster(t, api.serve(), "c1")
			assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/test/c1")
			checkRefusalExplanation(t, resp.Diagnostics, killed, tc.saysKills)
			if !resp.State.Raw.IsNull() {
				t.Errorf("state was written for a cluster this create did not make: %v", resp.State.Raw)
			}
		})
	}
}

func checkRefusalExplanation(t *testing.T, ds diag.Diagnostics, killed string, want bool) {
	t.Helper()
	found, kills := false, false
	for _, d := range ds.Errors() {
		found = found || strings.Contains(d.Detail(), `cluster "c1" already exists in project`)
		if strings.Contains(d.Detail(), "Most often") {
			t.Error("ranked possible causes without evidence")
		}
		kills = kills || strings.Contains(d.Detail(), killed)
	}
	if !found {
		t.Errorf("the platform's own message is missing: %v", ds.Errors())
	}
	if kills != want {
		t.Errorf("names an interrupted apply = %v, want %v: %v", kills, want, ds.Errors())
	}
}

// A kind without tags is refused on its configured id alone, and the reason
// names the kind with the article English gives it.
func TestA409ForAKindWithoutTagsNamesTheKindWithItsArticle(t *testing.T) {
	for kind, want := range map[string]string{
		"instance group": "since an instance group has no tags to carry a create token",
		"network":        "since a network has no tags to carry a create token",
	} {
		c := convergingCreate{kind: kind, resourceName: ResourceName("test"), importID: func(id string) string { return id }}
		var diags diag.Diagnostics
		c.addNotOurs(&diags, "x", createLookup{}, "answered 409", createAnswer{})
		if errs := diags.Errors(); len(errs) != 1 || !strings.Contains(errs[0].Detail(), want) {
			t.Errorf("%s: the refusal doesn't say %q: %v", kind, want, errs)
		}
	}
}

// A 409 the platform gives a next step of its own, such as a subnet create on
// a network the platform owns, is refused with the import alone. The
// platform's "replace the resource" would undo the import's way back.
func TestA409ForOneThatExistsGivesOnlyTheImport(t *testing.T) {
	c := convergingCreate{kind: "subnet", resourceName: ResourceName("test"), importID: func(id string) string { return id }}
	a := createAnswer{
		resp: &http.Response{StatusCode: http.StatusConflict, Status: "409 Conflict"},
		body: []byte(`{"error":{"code":409,"message":"immutable field: network \"n\" is cluster-provisioned",` +
			`"details":[{"reason":"CONFLICT_IMMUTABLE"}]}}`),
	}
	var diags diag.Diagnostics
	c.addNotOurs(&diags, "x", createLookup{found: true}, "answered 409", a)
	errs := diags.Errors()
	if len(errs) != 1 {
		t.Fatalf("want one error, got %v", errs)
	}
	detail := errs[0].Detail()
	for _, want := range []string{"terraform import <address> x", "CONFLICT_IMMUTABLE"} {
		if !strings.Contains(detail, want) {
			t.Errorf("the refusal doesn't say %q:\n%s", want, detail)
		}
	}
	if strings.Contains(detail, "-replace") {
		t.Errorf("the refusal gives the platform's next step too:\n%s", detail)
	}
}

// A 504 whose workflow start timed out names the cluster it persisted. That
// cluster is recorded and waited out like a 201.
func TestACluster504NamingTheClusterIsWaitedOut(t *testing.T) {
	api := newClusterAPI(t)
	api.answer = func(_ int, id string, w http.ResponseWriter) bool {
		w.WriteHeader(http.StatusGatewayTimeout)
		api.write(w, map[string]any{"error": map[string]any{
			"code": 504, "message": "deadline exceeded", "reason": "DEADLINE_EXCEEDED",
			"details": []any{map[string]any{"reason": "DEADLINE_EXCEEDED",
				"metadata": map[string]any{"clusterId": id, "selfLink": "/x/" + id}}},
		}})
		return true
	}
	resp := createCluster(t, api.serve(), "")
	if resp.Diagnostics.HasError() {
		t.Fatalf("a 504 naming the cluster failed the create: %v", resp.Diagnostics.Errors())
	}
	if got := stateID(t, resp.State); got == "" || got != api.sent[0] {
		t.Errorf("id in state = %q, want %q", got, api.sent[0])
	}
	if len(api.sent) != 1 {
		t.Errorf("creates sent = %v, want one", api.sent)
	}
}

// Nothing can say whether the create landed. The generated id goes to state
// anyway, so the next run reads it back rather than creating a second cluster.
func TestALostAnswerThatCannotBeReadBackRecordsTheID(t *testing.T) {
	api := newClusterAPI(t)
	api.readsFail = true
	api.answer = func(_ int, _ string, w http.ResponseWriter) bool { return loseAnswer(t, w) }
	resp := createCluster(t, api.serve(), "")
	if !resp.Diagnostics.HasError() {
		t.Fatal("an unconfirmed create reported success")
	}
	if got := stateID(t, resp.State); got == "" || got != api.sent[0] {
		t.Errorf("id in state = %q, want the one sent, %v", got, api.sent)
	}
	if len(api.sent) != 1 {
		t.Errorf("creates sent = %v, want one", api.sent)
	}
	// What the configuration asked for is kept, so the refresh that follows
	// reads the cluster against it rather than as an import.
	var clusterType types.String
	resp.State.GetAttribute(context.Background(), path.Root("cluster_type"), &clusterType)
	if clusterType.ValueString() != "/v1/regions/test/compute/cluster-types/test" {
		t.Errorf("cluster_type in state = %s, want the configured one", clusterType)
	}
}

// A configured id may name a cluster this state never managed. When neither
// the create nor the read back answers, nothing goes to state: a tainted row
// under that id would let the next run refresh someone else's cluster and plan
// to destroy it. Both the lost answer and a gateway error end the same way.
func TestAnUnconfirmedCreateWithAConfiguredIDRecordsNothing(t *testing.T) {
	for name, answer := range map[string]func(*clusterAPI, http.ResponseWriter) bool{
		"lost answer": func(_ *clusterAPI, w http.ResponseWriter) bool { return loseAnswer(t, w) },
		"502": func(api *clusterAPI, w http.ResponseWriter) bool {
			w.WriteHeader(http.StatusBadGateway)
			api.write(w, map[string]any{"error": map[string]any{"code": 502, "message": "bad gateway"}})
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newClusterAPI(t)
			api.readsFail = true
			api.answer = func(_ int, _ string, w http.ResponseWriter) bool { return answer(api, w) }
			resp := createCluster(t, api.serve(), "c1")
			if !resp.Diagnostics.HasError() {
				t.Fatal("an unconfirmed create reported success")
			}
			if !resp.State.Raw.IsNull() {
				t.Errorf("state was written for a configured id this create could not confirm: %v", resp.State.Raw)
			}
			if len(api.sent) != 1 {
				t.Errorf("creates sent = %v, want one", api.sent)
			}
		})
	}
}

// The next run after that, when the create had landed, stops with the import
// command rather than adopting a cluster it cannot show it made.
func TestAConfiguredIDThatLandedUnconfirmedIsRefusedNextRun(t *testing.T) {
	api := newClusterAPI(t)
	api.tags["c1"] = map[string]string{createTokenTag(): "from-the-earlier-run"}
	resp := createCluster(t, api.serve(), "c1")
	assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/test/c1")
	if !resp.State.Raw.IsNull() {
		t.Errorf("state was written for a cluster this create cannot show it made: %v", resp.State.Raw)
	}
}

func TestDurableTokenMismatchRefusalIncludesImport(t *testing.T) {
	for name, tags := range map[string]map[string]string{
		"missing token":   nil,
		"different token": {createTokenTag(): "from-another-run"},
	} {
		t.Run(name, func(t *testing.T) {
			api := newClusterAPI(t)
			api.tags["c1"] = tags
			resp := createCluster(t, api.serve(), "c1", "durable")
			assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/test/c1")
			if !resp.State.Raw.IsNull() {
				t.Errorf("state was written for a cluster with the wrong create token: %v", resp.State.Raw)
			}
			if len(api.sent) != 0 {
				t.Errorf("creates sent = %v, want none", api.sent)
			}
		})
	}
}

func TestPlanAndApplyRecoveryAdviceMatch(t *testing.T) {
	tests := []struct {
		name, kind, resourceName, id, importID string
		durable                                bool
		plan                                   map[string]tftypes.Value
		body                                   map[string]any
		planDetail                             string
		newResource                            func(*Meta) resource.Resource
	}{
		{
			name: "cluster missing token", kind: nameCluster, resourceName: clusterResourceSuffix,
			id: "c1", importID: "test/test/c1", durable: true,
			plan: map[string]tftypes.Value{
				"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
				createTokenAttribute: str("configured"),
			},
			body: map[string]any{"id": "c1", "state": "active"},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&clusterResource{}, meta)
			},
		},
		{
			name: "cluster different token", kind: nameCluster, resourceName: clusterResourceSuffix,
			id: "c1", importID: "test/test/c1", durable: true,
			plan: map[string]tftypes.Value{
				"id": str("c1"), "cluster_type": str("/v1/regions/test/compute/cluster-types/test"),
				createTokenAttribute: str("configured"),
			},
			body: map[string]any{"id": "c1", "state": "active", "tags": map[string]string{createTokenTag(): "from-another-run"}},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&clusterResource{}, meta)
			},
		},
		{
			name: "instance group", kind: instanceGroupKind, resourceName: instanceGroupResourceSuffix,
			id: "pig", importID: "test/test/pig", plan: opsGroup("active"), body: deletingGroupBody("active"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&instanceGroupResource{}, meta)
			},
		},
		{
			name: "file store", kind: fileStoreKind, resourceName: fileStoreResourceSuffix,
			id: "fs1", importID: "test/elsewhere/fs1", plan: fileStorePlan(nil), body: fileStoreBody("active"),
			planDetail: "Terraform hides taint from this lookup, so the provider can't tell an object this state holds " +
				"tainted from a create from empty state. If this state holds it tainted, Terraform plans to replace it. " +
				"If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n" +
				"If another configuration or workspace manages it, choose another `id` for this one. If none does, " +
				"import it, replacing <address> with this resource's address, such as k0rdent_file_store.example:\n\n" +
				"    terraform import <address> test/elsewhere/fs1",
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&fileStoreResource{}, meta)
			},
		},
		{
			name: "project", kind: nameProject, resourceName: projectResourceSuffix,
			id: "cp-production", importID: "org-ml/cp-production",
			plan: map[string]tftypes.Value{"id": str("cp-production"), "organization_id": str("org-ml"), "region": str("test")},
			body: projectBody("active", "", ""),
			planDetail: "Terraform hides taint from this lookup, so the provider can't tell an object this state holds " +
				"tainted from a create from empty state. If this state holds it tainted, Terraform plans to replace it. " +
				"If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n" +
				"If another configuration or workspace manages it, choose another `id` for this one. If none does, " +
				"import it, replacing <address> with this resource's address, such as k0rdent_project.example:\n\n" +
				"    terraform import <address> org-ml/cp-production",
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&projectResource{}, meta)
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := recoveryAdviceServer(t, tc.kind, tc.body)
			defer server.Close()

			r := tc.newResource(testClusterMeta(t, server.URL, time.Minute))
			raw, s := testValue(t, r, tc.plan)
			plan := tfsdk.Plan{Raw: raw, Schema: s.Schema}
			config := tfsdk.Config{Raw: raw, Schema: s.Schema}
			var planDiags diag.Diagnostics
			guard, ok := r.(createGuard)
			if !ok {
				t.Fatal("resource does not implement createGuard")
			}
			guard.refuseExisting(context.Background(), plan, config, &planDiags)
			checkExactPlanDetail(t, planDiags, tc.planDetail)

			resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
			freshPrivate(t, &resp.Private, nil)
			r.Create(context.Background(), resource.CreateRequest{Plan: plan, Config: config}, &resp)

			advice := createRecoveryAdvice(tc.kind, ResourceName(tc.resourceName), tc.importID, tc.durable)
			planText, applyText := diagText(planDiags), diagText(resp.Diagnostics)
			if !strings.Contains(planText, advice) || !strings.Contains(applyText, advice) {
				t.Errorf("plan and apply don't share the recovery advice %q:\nplan:\n%s\napply:\n%s",
					advice, planText, applyText)
			}
		})
	}
}

func checkExactPlanDetail(t *testing.T, diags diag.Diagnostics, want string) {
	t.Helper()
	if want == "" {
		return
	}
	warnings := diags.Warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one", warnings)
	}
	if got := warnings[0].Detail(); got != want {
		t.Errorf("warning detail = %q, want %q", got, want)
	}
}

func recoveryAdviceServer(t *testing.T, kind string, body map[string]any) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict)
			if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": http.StatusConflict, "message": kind + " already exists",
			}}); err != nil {
				t.Errorf("write conflict: %v", err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(body); err != nil {
			t.Errorf("write %s: %v", kind, err)
		}
	}))
}

func TestDurableClusterLookupRequiresTheRequestedID(t *testing.T) {
	api := newClusterAPI(t)
	api.tags["c2"] = map[string]string{createTokenTag(): "durable"}
	api.readAnswer = func(w http.ResponseWriter) bool {
		api.write(w, api.cluster("c2"))
		return true
	}
	meta := testClusterMeta(t, api.serve().URL, time.Minute)
	observed := &clusterCreateObservation{token: "durable"}
	lookup := clusterCreateLookup(
		heldCluster{client: meta.Client, target: clusterTarget{region: "test", project: "test"}}, observed,
	)(context.Background(), "c1")
	if !lookup.found || lookup.token != "" || lookup.uid != "" {
		t.Errorf("lookup = %+v, want an existing object with no token or UID when GET c1 returns c2", lookup)
	}
	if observed.uid != "" {
		t.Errorf("observed UID = %q, want no identity recorded from c2", observed.uid)
	}
}

func TestNetworkRecoveryRequiresTheRequestedID(t *testing.T) {
	tags := map[string]string{createTokenTag(): "durable"}
	view := networkView{Network: network.Network{ID: "n2", Tags: &tags}}
	key := createKey{id: "n1", token: "durable", durableToken: true}
	if proof := view.createProof(key, "n1"); proof != "" {
		t.Errorf("create proof = %q for network n2 requested as n1, want no token proof", proof)
	}
}

// A file store has no tags to carry a token. A configured id that answers 409
// is reported with the import command, never adopted.
func TestAFileStore409WithAConfiguredIDIsRefused(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict)
			if _, err := w.Write([]byte(`{"error":{"code":409,"reason":"CONFLICT_DUPLICATE",` +
				`"message":"file store \"fs1\" already exists in project"}}`)); err != nil {
				t.Errorf("write: %v", err)
			}
			return
		}
		if err := json.NewEncoder(w).Encode(fileStoreBody("active")); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	defer server.Close()
	r := withMeta(&fileStoreResource{}, testClusterMeta(t, server.URL, time.Minute))
	raw, s := testValue(t, r, fileStorePlan(nil))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(raw.Type(), nil), Schema: s.Schema}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: raw, Schema: s.Schema}}, &resp)
	assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/elsewhere/fs1")
	if !resp.State.Raw.IsNull() {
		t.Errorf("state was written for a store this create cannot show it made: %v", resp.State.Raw)
	}
}

// The platform names the resource by the id it was sent. An answer that names
// another one is not taken at its word: adopting it would put an id in state
// that this create never asked for, and a later destroy would delete whatever
// it names. The create is refused, with both ids, and nothing is recorded.
func TestAnAnswerNamingAnotherIDIsRefused(t *testing.T) {
	for name, answer := range map[string]func(*clusterAPI, string, http.ResponseWriter){
		"201": func(api *clusterAPI, _ string, w http.ResponseWriter) {
			w.WriteHeader(http.StatusCreated)
			api.write(w, api.cluster("someone-else"))
		},
		"504": func(api *clusterAPI, _ string, w http.ResponseWriter) {
			w.WriteHeader(http.StatusGatewayTimeout)
			api.write(w, map[string]any{"error": map[string]any{
				"code": 504, "message": "deadline exceeded", "reason": "DEADLINE_EXCEEDED",
				"details": []any{map[string]any{"reason": "DEADLINE_EXCEEDED",
					"metadata": map[string]any{"clusterId": "someone-else"}}},
			}})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for configured, advice := range map[string]string{"": "import it", "c1": "import it", "token": "`create_token`"} {
				api := newClusterAPI(t)
				api.answer = func(_ int, id string, w http.ResponseWriter) bool {
					answer(api, id, w)
					return true
				}
				id, token := configured, []string(nil)
				if configured == "token" {
					id, token = "c1", []string{"durable"}
				}
				resp := createCluster(t, api.serve(), id, token...)
				if !resp.State.Raw.IsNull() {
					t.Errorf("configured %q: state was written for an id the create never sent: %v",
						configured, resp.State.Raw)
				}
				found := false
				for _, d := range resp.Diagnostics.Errors() {
					found = found || (strings.Contains(d.Summary(), "named another") &&
						strings.Contains(d.Detail(), `"someone-else"`) &&
						strings.Contains(d.Detail(), `"`+api.sent[0]+`"`) && strings.Contains(d.Detail(), advice))
				}
				if !found {
					t.Errorf("configured %q: no refusal naming both ids in %v", configured, resp.Diagnostics)
				}
				if len(api.sent) != 1 {
					t.Errorf("configured %q: creates sent = %v, want one", configured, api.sent)
				}
			}
		})
	}
}

// A tag PATCH replaces the platform's tags, and the user's never carry the
// create token, so the token the platform holds goes back in with them. A
// removal of every user tag still keeps it, and a cluster that holds none
// gets none made up.
func TestATagUpdateKeepsTheCreateToken(t *testing.T) {
	tok := createTokenTag()
	for _, tc := range []struct {
		name  string
		tags  *map[string]string
		token string
		want  map[string]string // nil for a nil result
	}{
		{"user tags", &map[string]string{"a": "b"}, "t1", map[string]string{"a": "b", tok: "t1"}},
		{"every user tag removed", &map[string]string{}, "t1", map[string]string{tok: "t1"}},
		{"no token held", &map[string]string{"a": "b"}, "", map[string]string{"a": "b"}},
		{"tags not sent", nil, "t1", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keepCreateToken(tc.tags, tc.token)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("got %v, want no tags sent", *got)
				}
				return
			}
			if got == nil || len(*got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for k, v := range tc.want {
				if (*got)[k] != v {
					t.Errorf("%s = %q, want %q", k, (*got)[k], v)
				}
			}
			if tc.tags != nil && tc.token != "" {
				if _, leaked := (*tc.tags)[tok]; leaked {
					t.Error("the user's tags were changed in place")
				}
			}
		})
	}
}

type importAdviceCase struct {
	name, kind, resourceName, importID  string
	durable, exactMatch                 bool
	quiet, held, noRequests             bool
	platformOwned, transportError       bool
	status, wantRequests, pageTwoStatus int
	plan, apply                         map[string]tftypes.Value
	body                                map[string]any
	pages                               []map[string]any
	wantWarning                         string
	direction                           *vpcPeeringDirection
	newResource                         func(*Meta) resource.Resource
}

func importAdviceCases(t *testing.T) []importAdviceCase {
	networkPlan := func(token string) map[string]tftypes.Value {
		values := map[string]tftypes.Value{
			"id": str("n1"), "region": str("test"), "project": str("test"),
			"evpn": nestedValue(t, &networkResource{}, "evpn", map[string]tftypes.Value{"service_type": str("l3vpn")}),
		}
		if token != "" {
			values[createTokenAttribute] = str(token)
		}
		return values
	}
	networkBody := func(token string) map[string]any {
		body := map[string]any{
			"id": "n1", "type": "evpn", "state": "active", "evpn": map[string]any{"type": "l3vpn"},
		}
		if token != "" {
			body["tags"] = map[string]string{createTokenTag(): token}
		}
		return body
	}
	platformBody := networkBody("")
	platformBody["clusterId"] = "cluster-uid"
	peeringPlan := func(id, vpc tftypes.Value) map[string]tftypes.Value {
		return map[string]tftypes.Value{
			"id": id, "vpc": vpc, "region": str("test"), "project": str("test"),
			"remote_vpc": str("/v1/regions/test/projects/other/networking/vpcs/far"),
		}
	}
	peeringImportPlan := peeringPlan(str("p1"), str("near"))
	peeringBody := func(id, remote string) map[string]any {
		return map[string]any{
			"id": id, "remoteVpc": remote, "state": "active",
			"tags": map[string]string{createTokenTag(): "from-another-run"},
		}
	}
	peeringImportBody := peeringBody("p1", "/v1/regions/test/projects/other/networking/vpcs/far")
	peeringDirection := func(remote string) *vpcPeeringDirection {
		return &vpcPeeringDirection{localVPC: "near", remoteVPC: remote}
	}
	tests := []importAdviceCase{
		{
			name: "network missing token", kind: nameNetwork, resourceName: networkResourceSuffix,
			importID: "test/test/n1", durable: true, plan: networkPlan("configured"), apply: networkPlan("configured"),
			wantWarning: `The network "n1" already exists`,
			body:        networkBody(""), newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network different token", kind: nameNetwork, resourceName: networkResourceSuffix,
			importID: "test/test/n1", durable: true, plan: networkPlan("configured"), apply: networkPlan("configured"),
			body: networkBody("from-another-run"), newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network generated token", kind: nameNetwork, resourceName: networkResourceSuffix,
			importID: "test/test/n1", plan: networkPlan(""), apply: networkPlan(""),
			body: networkBody("from-another-run"), newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network exact token", kind: nameNetwork, resourceName: networkResourceSuffix,
			importID: "test/test/n1", durable: true, exactMatch: true,
			plan: networkPlan("configured"), body: networkBody("configured"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network failed GET", kind: nameNetwork, quiet: true, status: http.StatusInternalServerError,
			plan: networkPlan("configured"), body: networkBody(""),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network unknown id", kind: nameNetwork, quiet: true, noRequests: true,
			plan: func() map[string]tftypes.Value {
				values := networkPlan("configured")
				values["id"] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
				return values
			}(),
			body: networkBody(""),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network held state", kind: nameNetwork, quiet: true, held: true, noRequests: true,
			plan: networkPlan("configured"), body: networkBody(""),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "network platform owned", kind: nameNetwork, platformOwned: true,
			plan: networkPlan("configured"), body: platformBody,
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&networkResource{}, meta)
			},
		},
		{
			name: "subnet", kind: nameSubnet, resourceName: subnetResourceSuffix, importID: "test/test/n1/s1",
			plan: map[string]tftypes.Value{"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test")},
			apply: map[string]tftypes.Value{
				"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test"),
				"address_pool":  str("/v1/regions/test/networking/address-pools/pool"),
				"prefix_length": tftypes.NewValue(tftypes.Number, 24),
			},
			body:        map[string]any{"id": "s1", "network": "n1", "state": "active", "tags": map[string]string{createTokenTag(): "from-another-run"}},
			newResource: func(meta *Meta) resource.Resource { return withMeta(&subnetResource{}, meta) },
		},
		{
			name: "subnet unknown network", kind: nameSubnet, quiet: true, noRequests: true,
			plan: map[string]tftypes.Value{
				"id": str("s1"), "network": tftypes.NewValue(tftypes.String, tftypes.UnknownValue), "region": str("test"), "project": str("test"),
			},
			body:        map[string]any{"id": "s1", "network": "n1", "state": "active"},
			newResource: func(meta *Meta) resource.Resource { return withMeta(&subnetResource{}, meta) },
		},
		{
			name: "subnet platform owned", kind: nameSubnet, platformOwned: true,
			plan: map[string]tftypes.Value{
				"id": str("s1"), "network": str("n1"), "region": str("test"), "project": str("test"),
			},
			body:        map[string]any{"id": "s1", "network": "n1", "state": "active", "clusterId": "cluster-uid"},
			newResource: func(meta *Meta) resource.Resource { return withMeta(&subnetResource{}, meta) },
		},
		{
			name: "VPC peering", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix, importID: "test/test/near/p1",
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringImportPlan, body: peeringImportBody,
			direction: peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering missing", kind: vpcPeeringKind, quiet: true,
			plan: peeringImportPlan, body: peeringImportBody, pages: []map[string]any{{"peerings": []any{}}},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering failed list", kind: vpcPeeringKind, quiet: true, status: http.StatusInternalServerError,
			plan: peeringImportPlan, body: peeringImportBody,
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering transport error", kind: vpcPeeringKind, quiet: true, transportError: true,
			plan: peeringImportPlan, body: peeringImportBody,
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering unknown vpc", kind: vpcPeeringKind, quiet: true, noRequests: true,
			plan: peeringPlan(str("p1"), tftypes.NewValue(tftypes.String, tftypes.UnknownValue)), body: peeringImportBody,
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering same direction another id", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID:    "test/test/near/existing",
			wantWarning: `The VPC peering "existing" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringImportPlan,
			apply:       peeringImportPlan,
			body:        peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			direction:   peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering generated id same direction", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID:    "test/test/near/existing",
			wantWarning: `The VPC peering "existing" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringPlan(tftypes.NewValue(tftypes.String, tftypes.UnknownValue), str("near")),
			apply:       peeringPlan(tftypes.NewValue(tftypes.String, tftypes.UnknownValue), str("near")),
			body:        peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			direction:   peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering direction wins over id with id first", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID:    "test/test/near/p2",
			wantWarning: `The VPC peering "p2" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringImportPlan,
			apply:       peeringImportPlan,
			body:        peeringBody("p2", "/v1/regions/test/projects/other/networking/vpcs/far"),
			direction:   peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			pages: []map[string]any{{"peerings": []any{
				peeringBody("p1", "/v1/regions/test/projects/other/networking/vpcs/elsewhere"),
				peeringBody("p2", "/v1/regions/test/projects/other/networking/vpcs/far"),
			}}},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering direction wins over id with direction first", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID:    "test/test/near/p2",
			wantWarning: `The VPC peering "p2" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringImportPlan,
			apply:       peeringImportPlan,
			body:        peeringBody("p2", "/v1/regions/test/projects/other/networking/vpcs/far"),
			direction:   peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			pages: []map[string]any{{"peerings": []any{
				peeringBody("p2", "/v1/regions/test/projects/other/networking/vpcs/far"),
				peeringBody("p1", "/v1/regions/test/projects/other/networking/vpcs/elsewhere"),
			}}},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering unknown remote", kind: vpcPeeringKind, quiet: true,
			plan: func() map[string]tftypes.Value {
				plan := peeringPlan(str("p1"), str("near"))
				plan[nameRemoteVPC] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
				return plan
			}(),
			body: peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering unknown id and remote", kind: vpcPeeringKind, quiet: true, noRequests: true,
			plan: func() map[string]tftypes.Value {
				plan := peeringPlan(tftypes.NewValue(tftypes.String, tftypes.UnknownValue), str("near"))
				plan[nameRemoteVPC] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
				return plan
			}(),
			body: peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering bare remote id", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID:    "test/test/near/existing",
			wantWarning: `The VPC peering "existing" already declares "near" to "/v1/regions/test/projects/test/networking/vpcs/far"`,
			plan: func() map[string]tftypes.Value {
				plan := peeringPlan(str("p1"), str("near"))
				plan[nameRemoteVPC] = str("far")
				return plan
			}(),
			apply: func() map[string]tftypes.Value {
				plan := peeringPlan(str("p1"), str("near"))
				plan[nameRemoteVPC] = str("far")
				return plan
			}(),
			body:      peeringBody("existing", "/v1/regions/test/projects/test/networking/vpcs/far"),
			direction: peeringDirection("/v1/regions/test/projects/test/networking/vpcs/far"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering different direction", kind: vpcPeeringKind, quiet: true,
			plan: peeringImportPlan,
			body: peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/elsewhere"),
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering match on page two", kind: vpcPeeringKind, resourceName: vpcPeeringResourceSuffix,
			importID: "test/test/near/existing", wantRequests: 2,
			wantWarning: `The VPC peering "existing" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			plan:        peeringImportPlan,
			apply:       peeringImportPlan,
			body:        peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			direction:   peeringDirection("/v1/regions/test/projects/other/networking/vpcs/far"),
			pages: []map[string]any{
				{"peerings": []any{peeringBody("other", "/v1/regions/test/projects/other/networking/vpcs/elsewhere")}, "nextPageToken": "page-2"},
				{"peerings": []any{peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far")}},
			},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering page two fails", kind: vpcPeeringKind, quiet: true,
			wantRequests: 2, pageTwoStatus: http.StatusInternalServerError,
			plan: peeringImportPlan,
			body: peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far"),
			pages: []map[string]any{
				{"peerings": []any{peeringBody("other", "/v1/regions/test/projects/other/networking/vpcs/elsewhere")}, "nextPageToken": "page-2"},
				{"peerings": []any{peeringBody("existing", "/v1/regions/test/projects/other/networking/vpcs/far")}},
			},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "VPC peering held state", kind: vpcPeeringKind, quiet: true, held: true, noRequests: true,
			plan: peeringImportPlan, body: peeringImportBody,
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&vpcPeeringResource{}, meta)
			},
		},
		{
			name: "security group", kind: securityGroupKind, resourceName: securityGroupResourceSuffix, importID: "test/test/g1",
			plan: map[string]tftypes.Value{"id": str("g1"), "region": str("test"), "project": str("test"),
				"ingress": ruleList(t, &securityGroupResource{}, "ingress", 1)},
			apply: map[string]tftypes.Value{"id": str("g1"), "region": str("test"), "project": str("test"),
				"ingress": ruleList(t, &securityGroupResource{}, "ingress", 1)},
			body: map[string]any{
				"id": "g1", "state": "active", "rules": map[string]any{"ingress": []any{}, "egress": []any{}},
				"tags": map[string]any{createTokenTag(): "from-another-run"},
			},
			newResource: func(meta *Meta) resource.Resource {
				return withMeta(&securityGroupResource{}, meta)
			},
		},
	}
	return tests
}

func TestImportRecoveryWarningText(t *testing.T) {
	var diags diag.Diagnostics
	existing{kind: nameNetwork, resourceName: ResourceName(networkResourceSuffix), id: "n1"}.warnImportRecovery(
		&diags, "test/test/n1", false)
	warnings := diags.Warnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %v, want one", warnings)
	}
	want := "Terraform hides taint from this lookup, so the provider can't tell an object this state holds " +
		"tainted from a create from empty state. If this state holds it tainted, Terraform plans to replace it. " +
		"If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.\n\n" +
		"If another configuration or workspace manages it, choose another `id` for this one. If none does, " +
		"import it, replacing <address> with this resource's address, such as k0rdent_network.example:\n\n" +
		"    terraform import <address> test/test/n1"
	if got := warnings[0].Detail(); got != want {
		t.Errorf("warning detail = %q, want %q", got, want)
	}
}

type peeringReplacementCase struct {
	name                    string
	change                  map[string]tftypes.Value
	marker                  []byte
	peerings                []any
	wantWarning, wantImport string
}

func TestPeeringReplacement(t *testing.T) {
	const far = "/v1/regions/test/projects/other/networking/vpcs/far"
	const elsewhere = "/v1/regions/test/projects/other/networking/vpcs/elsewhere"
	peering := func(id, remote string) map[string]any {
		return map[string]any{"id": id, "remoteVpc": remote, "state": "active"}
	}
	tests := []peeringReplacementCase{
		{
			name: "same fixed id", peerings: []any{peering("p1", far)},
		},
		{
			name: "same generated id", change: map[string]tftypes.Value{
				"id": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
			}, peerings: []any{peering("p1", far)},
		},
		{
			name: "id", change: map[string]tftypes.Value{"id": str("p3")},
			peerings:    []any{peering("p1", far), peering("p3", far)},
			wantWarning: `The VPC peering "p3" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p3",
		},
		{
			name: "region", change: map[string]tftypes.Value{"region": str("test2")},
			peerings:    []any{peering("p1", far)},
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test2/test/near/p1",
		},
		{
			name: "project", change: map[string]tftypes.Value{"project": str("test2")},
			peerings:    []any{peering("p1", far)},
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test2/near/p1",
		},
		{
			name: "vpc", change: map[string]tftypes.Value{"vpc": str("near2")},
			peerings:    []any{peering("p1", far)},
			wantWarning: `The VPC peering "p1" already declares "near2" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near2/p1",
		},
		{
			name: "remote_vpc", change: map[string]tftypes.Value{nameRemoteVPC: str(elsewhere)},
			peerings:    []any{peering("p1", elsewhere)},
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/elsewhere"`,
			wantImport:  "test/test/near/p1",
		},
		{
			name: "display_name", change: map[string]tftypes.Value{nameDisplayName: str("new")},
			peerings:    []any{peering("p1", far), peering("p2", far)},
			wantWarning: `The VPC peering "p2" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p2",
		},
		{
			name: "description", change: map[string]tftypes.Value{nameDescription: str("new")},
			peerings:    []any{peering("p1", far), peering("p2", far)},
			wantWarning: `The VPC peering "p2" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p2",
		},
		{
			name: "tags", change: map[string]tftypes.Value{"tags": tfTags(map[string]string{"env": "new"})},
			peerings:    []any{peering("p1", far), peering("p2", far)},
			wantWarning: `The VPC peering "p2" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p2",
		},
		{
			name: "undecodable marker", marker: []byte("true"), peerings: []any{peering("p1", far)},
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p1",
		},
		{
			name: "bad import marker", marker: []byte(`{"ImportID":"bad","RemoteVPC":"far"}`),
			peerings:    []any{peering("p1", far)},
			wantWarning: `The VPC peering "p1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/p1",
		},
		{
			name: "invalid matching marker", change: map[string]tftypes.Value{"id": str("P1")},
			marker:      []byte(`{"ImportID":"test/test/near/P1","RemoteVPC":"` + far + `"}`),
			peerings:    []any{peering("P1", far)},
			wantWarning: `The VPC peering "P1" already declares "near" to "/v1/regions/test/projects/other/networking/vpcs/far"`,
			wantImport:  "test/test/near/P1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) { checkPeeringReplacement(t, tc, far) })
	}
}

func checkPeeringReplacement(t *testing.T, tc peeringReplacementCase, heldRemote string) {
	t.Helper()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/peerings") {
			lists.Add(1)
			writeJSON(w, map[string]any{"peerings": tc.peerings})
			return
		}
		http.NotFound(w, req)
	}))
	defer server.Close()
	r := withMeta(&vpcPeeringResource{}, testClusterMeta(t, server.URL, time.Minute))
	values := map[string]tftypes.Value{
		"id": str("p1"), "vpc": str("near"), "region": str("test"), "project": str("test"),
		nameRemoteVPC: str(heldRemote),
	}
	held, s := testValue(t, r, values)
	for name, value := range tc.change {
		values[name] = value
	}
	planned, _ := testValue(t, r, values)
	plan := tfsdk.Plan{Raw: planned, Schema: s.Schema}
	config := tfsdk.Config{Raw: planned, Schema: s.Schema}
	first := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Raw: held, Schema: s.Schema}}
	freshPrivate(t, &first.Private, nil)
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: config, Plan: first.Plan, State: tfsdk.State{Raw: held, Schema: s.Schema}, Private: first.Private,
	}, &first)
	if first.Diagnostics.HasError() {
		t.Fatalf("plan from held state: %v", first.Diagnostics)
	}
	if tc.marker != nil {
		diags := first.Private.SetKey(t.Context(), peeringPlannedFromStateKey.name, tc.marker)
		if diags.HasError() {
			t.Fatalf("set malformed marker: %v", diags)
		}
	}
	replacement := resource.ModifyPlanResponse{Plan: plan, Private: first.Private}
	r.ModifyPlan(t.Context(), resource.ModifyPlanRequest{
		Config: config, Plan: plan, Private: first.Private,
		State: tfsdk.State{Raw: tftypes.NewValue(planned.Type(), nil), Schema: s.Schema},
	}, &replacement)
	if got := lists.Load(); got != 1 {
		t.Errorf("replacement list requests = %d, want one", got)
	}
	if _, ok := peeringPlannedFromStateKey.get(t.Context(), replacement.Private); ok {
		t.Error("replacement create persisted the prior peering marker")
	}
	text := diagText(replacement.Diagnostics)
	if tc.wantWarning == "" {
		if len(replacement.Diagnostics) != 0 {
			t.Errorf("replacement diagnostics = %v, want none", replacement.Diagnostics)
		}
		return
	}
	wantImport := "terraform import <address> " + tc.wantImport
	if !strings.Contains(text, tc.wantWarning) || !strings.Contains(text, wantImport) {
		t.Errorf("replacement diagnostics = %q, want %q and %q", text, tc.wantWarning, wantImport)
	}
}

func TestVPCPeeringCreateWarnsAfterUpdatedObjectDisappears(t *testing.T) {
	const peerings = "/v1/regions/test/projects/test/networking/vpcs/near/peerings"
	const remote = "/v1/regions/test/projects/other/networking/vpcs/far"
	var gone atomic.Bool
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/auth/token"):
			writeJSON(w, map[string]any{"access_token": "t", "token_type": "Bearer", "expires_in": 900})
		case req.Method == http.MethodDelete && req.URL.Path == peerings+"/p1":
			writeTestError(t, w, http.StatusForbidden, "cannot delete peering")
		case req.URL.Path == peerings+"/p1" && !gone.Load():
			writeJSON(w, map[string]any{"id": "p1", "remoteVpc": remote, "state": "active", "uid": "083eaa4f-54ef-4777-80e4-5bc872a7b470"})
		case req.URL.Path == peerings && gone.Load():
			lists.Add(1)
			writeJSON(w, map[string]any{"peerings": []any{
				map[string]any{"id": "p2", "remoteVpc": remote, "state": "active"},
			}})
		default:
			writeTestError(t, w, http.StatusNotFound, "peering not found")
		}
	}))
	defer server.Close()
	config := map[string]tftypes.Value{"id": str("p1"), "vpc": str("near"), nameRemoteVPC: str(remote)}
	run := newProtocolRun(t, server.URL, vpcPeeringResourceSuffix, config, map[string]string{"create": "15m"})
	prior, private := run.read(run.config, legacyUID(t, "083eaa4f-54ef-4777-80e4-5bc872a7b470"))
	if prior.IsNull() {
		t.Fatal("refresh lost the original peering before the update")
	}
	run.config = withOperationTimeout(t, run.config, "create", "30m")
	update := run.plan(prior, private)
	if len(update.replace) != 0 || prior.Equal(update.state) {
		t.Fatalf("timeout change must plan an in-place update, requires replace: %v", update.replace)
	}
	updated := run.apply(t.Context(), prior, update)
	if errs := diagnosticErrors(updated.diags); len(errs) != 0 {
		t.Fatalf("apply timeout change: %v", errs)
	}
	conforms(t, update.state, updated.state)
	if bytes.Contains(updated.private, []byte(peeringPlannedFromStateKey.name)) {
		t.Error("update persisted the replacement marker")
	}

	t.Run("failed replacement delete", func(t *testing.T) {
		null := tftypes.NewValue(run.obj, nil)
		replacement := run.plan(null, update.private)
		failed := run.destroy(updated.state, replacement.private)
		if errs := diagnosticErrors(failed.diags); len(errs) == 0 || failed.state.IsNull() {
			t.Fatalf("replacement delete should fail and retain state, errors: %v", errs)
		}
		if bytes.Contains(failed.private, []byte(peeringPlannedFromStateKey.name)) {
			t.Error("failed replacement delete persisted the replacement marker")
		}
	})

	gone.Store(true)
	t.Run("after update", func(t *testing.T) {
		checkVPCPeeringCreateAfterRefresh(t, run, updated.state, updated.private, &lists)
	})
	t.Run("after refresh of legacy private state", func(t *testing.T) {
		checkVPCPeeringCreateAfterRefresh(t, run, updated.state, update.private, &lists)
	})
}

func checkVPCPeeringCreateAfterRefresh(t *testing.T, run *protocolRun, state tftypes.Value, private []byte, lists *atomic.Int32) {
	t.Helper()
	refreshed, refreshedPrivate := run.read(state, private)
	if !refreshed.IsNull() {
		t.Fatal("refresh retained the missing peering")
	}
	before := lists.Load()
	plan := run.plan(refreshed, refreshedPrivate)
	warnings := strings.Join(plan.warnings, "\n")
	if requests := lists.Load() - before; requests != 1 || len(plan.warnings) != 1 ||
		!strings.Contains(warnings, `The VPC peering "p2" already declares`) ||
		!strings.Contains(warnings, "terraform import <address> test/test/near/p2") {
		t.Errorf("create after refresh sent %d list requests and returned warnings %q, want one lookup and advice to import p2", requests, plan.warnings)
	}
}

func TestPlanImportAdvice(t *testing.T) {
	for _, tc := range importAdviceCases(t) {
		t.Run(tc.name, func(t *testing.T) { runImportAdviceCase(t, tc) })
	}
}

func TestPlanOmitsImportAdviceForObjectsBeingDeleted(t *testing.T) {
	for _, tc := range importAdviceCases(t) {
		switch tc.name {
		case "network missing token", "subnet", "security group":
			for _, state := range []string{"deleting", "deleted"} {
				t.Run(tc.kind+"/"+state, func(t *testing.T) {
					tc.body = maps.Clone(tc.body)
					tc.body["state"] = state
					tc.quiet = true
					runImportAdviceCase(t, tc)
				})
			}
		}
	}
}

func runImportAdviceCase(t *testing.T, tc importAdviceCase) {
	requests, listRequests := 0, 0
	server := importAdviceServer(t, tc)
	defer server.Close()

	meta := testClusterMeta(t, server.URL, time.Minute)
	meta.Client.ClientInterface = requestCountingClient{
		ClientInterface: meta.Client.ClientInterface, requests: &requests, listRequests: &listRequests,
	}
	r := tc.newResource(meta)
	planRaw, s := testValue(t, r, tc.plan)
	plan := tfsdk.Plan{Raw: planRaw, Schema: s.Schema}
	state := tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}
	if tc.held {
		state = tfsdk.State{Raw: planRaw, Schema: s.Schema}
	}
	planResp := resource.ModifyPlanResponse{Plan: plan}
	modifiable, ok := r.(resource.ResourceWithModifyPlan)
	if !ok {
		t.Fatal("resource does not implement ModifyPlan")
	}
	modifiable.ModifyPlan(context.Background(), resource.ModifyPlanRequest{
		Config: tfsdk.Config{Raw: planRaw, Schema: s.Schema}, Plan: plan, State: state,
	}, &planResp)
	wantRequests := tc.wantRequests
	if wantRequests == 0 {
		wantRequests = 1
	}
	if tc.noRequests {
		wantRequests = 0
	}
	if requests != wantRequests {
		t.Errorf("plan requests = %d, want %d", requests, wantRequests)
	}
	if !checkImportAdvicePlan(t, tc, planResp) {
		return
	}
	planText := diagText(planResp.Diagnostics)
	advice := createRecoveryAdvice(tc.kind, ResourceName(tc.resourceName), tc.importID, tc.durable)
	if tc.direction != nil {
		advice = tc.direction.recoveryAdvice(importAdvicePeeringID(t, tc.body), tc.importID)
	}
	if tc.apply == nil {
		if !strings.Contains(planText, advice) {
			t.Errorf("plan doesn't include the recovery advice %q:\n%s", advice, planText)
		}
		return
	}
	listRequests = 0
	applyRaw, _ := testValue(t, r, tc.apply)
	applyResp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(applyRaw.Type(), nil), Schema: s.Schema}}
	freshPrivate(t, &applyResp.Private, nil)
	r.Create(context.Background(), resource.CreateRequest{
		Plan: tfsdk.Plan{Raw: applyRaw, Schema: s.Schema}, Config: tfsdk.Config{Raw: applyRaw, Schema: s.Schema},
	}, &applyResp)
	checkImportAdviceApply(t, tc, planText, diagText(applyResp.Diagnostics), advice, listRequests)
}

func checkImportAdviceApply(t *testing.T, tc importAdviceCase, planText, applyText, advice string, listRequests int) {
	t.Helper()
	wantApplyLists := 0
	if tc.direction != nil {
		wantApplyLists = 1
		if tc.pages != nil {
			wantApplyLists = len(tc.pages)
		}
		checkDirectionApply(t, tc.kind, applyText, advice)
	}
	if listRequests != wantApplyLists {
		t.Errorf("apply list requests = %d, want %d", listRequests, wantApplyLists)
	}
	if !strings.Contains(planText, advice) || !strings.Contains(applyText, advice) {
		t.Errorf("plan and apply don't share the recovery advice %q:\nplan:\n%s\napply:\n%s", advice, planText, applyText)
	}
	if tc.direction != nil && strings.Contains(applyText, "choose another `id`") {
		t.Errorf("apply direction conflict suggests changing the id:\n%s", applyText)
	}
}

func checkDirectionApply(t *testing.T, kind, applyText, advice string) {
	t.Helper()
	if strings.Contains(applyText, "Terraform hides taint") {
		t.Errorf("apply direction advice carries plan-only taint text:\n%s", applyText)
	}
	adviceAt := strings.Index(applyText, advice)
	for _, want := range []string{kind + " already exists", "CONFLICT_DIRECTION"} {
		if at := strings.Index(applyText, want); at < adviceAt {
			t.Errorf("apply API error %q doesn't follow the direction advice:\n%s", want, applyText)
		}
	}
}

// requestCountingClient sits below the provider and above generated path
// validation. Counting HTTP requests alone can't pin the unknown-value guards,
// because the generated client refuses an empty path parameter before transport.
type requestCountingClient struct {
	k0rdent.ClientInterface
	requests, listRequests *int
}

func (c requestCountingClient) GetNetwork(ctx context.Context, region k0rdent.RegionPathParam,
	project k0rdent.ProjectPathParam, id string, editors ...k0rdent.RequestEditorFn) (*http.Response, error) {
	*c.requests++
	return c.ClientInterface.GetNetwork(ctx, region, project, id, editors...)
}

func (c requestCountingClient) GetSubnet(ctx context.Context, region k0rdent.RegionPathParam,
	project k0rdent.ProjectPathParam, network, id string, editors ...k0rdent.RequestEditorFn) (*http.Response, error) {
	*c.requests++
	return c.ClientInterface.GetSubnet(ctx, region, project, network, id, editors...)
}

func (c requestCountingClient) GetSecurityGroup(ctx context.Context, region k0rdent.RegionPathParam,
	project k0rdent.ProjectPathParam, id string, editors ...k0rdent.RequestEditorFn) (*http.Response, error) {
	*c.requests++
	return c.ClientInterface.GetSecurityGroup(ctx, region, project, id, editors...)
}

func (c requestCountingClient) ListVPCPeerings(ctx context.Context, region k0rdent.RegionPathParam,
	project k0rdent.ProjectPathParam, vpc string, params *k0rdent.ListVPCPeeringsParams,
	editors ...k0rdent.RequestEditorFn) (*http.Response, error) {
	*c.requests++
	*c.listRequests++
	return c.ClientInterface.ListVPCPeerings(ctx, region, project, vpc, params, editors...)
}

func importAdvicePeeringID(t *testing.T, body map[string]any) string {
	t.Helper()
	id, ok := body["id"].(string)
	if !ok {
		t.Fatalf("peering id = %#v, want a string", body["id"])
	}
	return id
}

func importAdviceServer(t *testing.T, tc importAdviceCase) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusConflict)
			if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
				"code": http.StatusConflict, "message": tc.kind + " already exists",
				"details": []any{map[string]any{"reason": "CONFLICT_DIRECTION"}},
			}}); err != nil {
				t.Errorf("write conflict: %v", err)
			}
			return
		}
		if tc.transportError {
			loseAnswer(t, w)
			return
		}
		if writeMissingPeering(t, tc, w, r) {
			return
		}
		if r.URL.Query().Get("pageToken") == "page-2" && tc.pageTwoStatus != 0 {
			w.WriteHeader(tc.pageTwoStatus)
		} else if tc.status != 0 {
			w.WriteHeader(tc.status)
		}
		if err := json.NewEncoder(w).Encode(importAdviceBody(tc, r)); err != nil {
			t.Errorf("write %s: %v", tc.kind, err)
		}
	}))
}

func writeMissingPeering(t *testing.T, tc importAdviceCase, w http.ResponseWriter, r *http.Request) bool {
	t.Helper()
	if tc.kind != vpcPeeringKind || !strings.Contains(r.URL.Path, "/peerings/") ||
		strings.HasSuffix(r.URL.Path, "/peerings/"+importAdvicePeeringID(t, tc.body)) {
		return false
	}
	w.WriteHeader(http.StatusNotFound)
	if err := json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{
		"code": http.StatusNotFound, "message": "VPC peering not found",
	}}); err != nil {
		t.Errorf("write missing peering: %v", err)
	}
	return true
}

func importAdviceBody(tc importAdviceCase, r *http.Request) map[string]any {
	if tc.kind != vpcPeeringKind || !strings.HasSuffix(r.URL.Path, "/peerings") {
		return tc.body
	}
	if tc.pages == nil {
		return map[string]any{"peerings": []any{tc.body}}
	}
	if r.URL.Query().Get("pageToken") == "page-2" {
		return tc.pages[1]
	}
	return tc.pages[0]
}

func checkImportAdvicePlan(t *testing.T, tc importAdviceCase, resp resource.ModifyPlanResponse) bool {
	if tc.platformOwned {
		if !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), "owned by the platform") {
			t.Errorf("platform-owned plan diagnostics = %v, want an ownership error", resp.Diagnostics)
		}
		return false
	}
	if resp.Diagnostics.HasError() {
		t.Fatalf("plan: %v", resp.Diagnostics.Errors())
	}
	if tc.quiet {
		if len(resp.Diagnostics) != 0 {
			t.Errorf("plan diagnostics = %v, want none", resp.Diagnostics)
		}
		return false
	}
	if !checkImportAdviceMatch(t, tc, resp) {
		return false
	}
	text := diagText(resp.Diagnostics)
	if tc.direction != nil && strings.Contains(text, "choose another `id`") {
		t.Errorf("plan direction conflict suggests changing the id:\n%s", text)
	}
	for _, want := range []string{
		"If this state holds it tainted, Terraform plans to replace it.",
		"If this state doesn't hold it, applying fails with \"already exists\" and deletes nothing.",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("a possibly tainted held object gets advice %q, want %q:\n%s", text, want, text)
		}
	}
	return true
}

func checkImportAdviceMatch(t *testing.T, tc importAdviceCase, resp resource.ModifyPlanResponse) bool {
	text := diagText(resp.Diagnostics)
	if tc.wantWarning != "" && !strings.Contains(text, tc.wantWarning) {
		t.Errorf("plan diagnostics = %q, want %q", text, tc.wantWarning)
	}
	if !tc.exactMatch {
		return true
	}
	if len(resp.Diagnostics.Warnings()) != 1 || strings.Contains(text, "terraform import") {
		t.Errorf("an exact create-token match should only warn about claim settings:\n%s", text)
	}
	containsAll(t, "matched token plan", text, "matches the configured create token", "`evpn`, `infiniband` or `nvlink`")
	return false
}

// An id is taken until its old object is gone. Importing that object would put
// a row in state for something on its way out.
func TestACreateOverADeletingClusterSaysToWait(t *testing.T) {
	checkCreateOverDeleting(t, "cluster")
}

func TestACreateOverADeletingInstanceGroupSaysToWait(t *testing.T) {
	checkCreateOverDeleting(t, "instance group")
}

func checkCreateOverDeleting(t *testing.T, kind string) {
	t.Helper()
	platform := hardwarePlatform(t, kind)
	platform.conflictOnCreate = true
	platform.set("deleting")
	run := hardwareRun(t, kind, platform, nil, nil)
	null := tftypes.NewValue(run.obj, nil)
	got := run.apply(t.Context(), null, run.plan(null, nil))
	errs := diagnosticErrors(got.diags)
	if len(errs) != 1 || !got.state.IsNull() {
		t.Fatalf("errors %v, state %v, want one error and no row", errs, got.state)
	}
	containsAll(t, "the refusal", errs[0], fmt.Sprintf("The %s %q is still being deleted", kind, hardwareKinds[kind].id), "answers 404", "choose another `id`")
	if strings.Contains(errs[0], "import") {
		t.Errorf("the refusal advises an import:\n%s", errs[0])
	}
}

func TestACreateKeyNeverMakesUpAnID(t *testing.T) {
	for _, tagged := range []bool{false, true} {
		if key, err := newCreateKey(types.StringNull(), tagged); !errors.Is(err, errUnnamedCreate) || key != (createKey{}) {
			t.Errorf("a create without a name got %+v, %v", key, err)
		}
	}
	for n := range 100 {
		id := derivedIDScope{clusterTarget{region: "test", project: "elsewhere"}, networkResourceSuffix}.derive(fmt.Sprint("run-", n))
		if !apiIDPattern.MatchString(id) || len(id) > 63 {
			t.Fatalf("derived id %q does not match the API's pattern", id)
		}
		key, err := newCreateKey(types.StringValue(id), true)
		if err != nil || key.id != id {
			t.Fatalf("a configured id became %+v, %v", key, err)
		}
		if !strings.HasPrefix(key.token, randomTokenPrefix) || len(key.token) != len(randomTokenPrefix)+32 || legacyToken.MatchString(key.token) {
			t.Fatalf("token %q is not the prefix and 16 random bytes", key.token)
		}
	}
	key, err := newCreateKey(types.StringValue("mine"), false)
	if err != nil {
		t.Fatal(err)
	}
	if key.id != "mine" || key.derived || key.token != "" {
		t.Errorf("a configured id became %+v", key)
	}
}
