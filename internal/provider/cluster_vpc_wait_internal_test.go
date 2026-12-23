package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/fakeserver"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent/cluster"
)

type ownedVPCWaitProvider struct {
	*aiProvider
	t            *testing.T
	window       time.Duration
	interval     time.Duration
	pollInterval time.Duration
	handler      http.Handler
}

func (p *ownedVPCWaitProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	if p.pollInterval > 0 {
		var values map[string]tftypes.Value
		if err := req.Config.Raw.As(&values); err != nil {
			p.t.Fatal(err)
		}
		values["poll_interval"] = tftypes.NewValue(tftypes.String, p.pollInterval.String())
		req.Config.Raw = tftypes.NewValue(req.Config.Raw.Type(), values)
	}
	p.aiProvider.Configure(ctx, req, resp)
	if resp.Diagnostics.HasError() {
		return
	}
	meta, ok := resp.ResourceData.(*Meta)
	if !ok || meta == nil {
		p.t.Fatalf("provider configuration returned %T, want *Meta", resp.ResourceData)
	}
	meta.Wait.OwnedVPCWindow = p.window
	if p.interval > 0 {
		meta.Wait.OwnedVPCInterval = p.interval
	}
	if p.handler != nil {
		meta.Client = testHandlerClient(p.t, p.handler)
	}
}

func ownedVPCClusterRun(t *testing.T, fake *fakeserver.Fake, id string, window time.Duration) *protocolRun {
	t.Helper()
	testProvider := &ownedVPCWaitProvider{
		t: t, window: window, interval: 5 * time.Millisecond,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(map[string]string{
			EnvVar(envClientID): fake.Secrets["FAKE_CLIENT_ID"], EnvVar(envClientSecret): fake.Secrets["FAKE_CLIENT_SECRET"],
		}))},
	}
	return newProtocolRunWithProvider(t, fake.URL, clusterResourceSuffix, map[string]tftypes.Value{
		"id": str(id), "project": str(formalProject), "region": str(formalRegion),
		"cluster_type": str("/v1/regions/" + formalRegion + "/compute/cluster-types/gpu-training"), createTokenAttribute: str("owned-vpc-wait-" + id),
	}, map[string]string{"create": "2s"}, testProvider)
}

func createOwnedVPCCluster(t *testing.T, run *protocolRun, fake *fakeserver.Fake, emptyLists int) applied {
	t.Helper()
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	if code := fakeserver.SetEmptyOwnedVPCLists(fake.URL, fake.Secrets["FAKE_OWNER_TOKEN"], emptyLists); code != http.StatusNoContent {
		t.Fatalf("arming %d empty owned-VPC lists answered HTTP %d", emptyLists, code)
	}
	created := run.apply(t.Context(), null, planned)
	conforms(t, planned.state, created.state)
	return created
}

func stringFromState(t *testing.T, state tftypes.Value, attribute string) *string {
	t.Helper()
	var attrs map[string]tftypes.Value
	if err := state.As(&attrs); err != nil {
		t.Fatal(err)
	}
	var value *string
	if err := attrs[attribute].As(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func ownedVPCFromState(t *testing.T, state tftypes.Value) *string {
	t.Helper()
	return stringFromState(t, state, "vpc")
}

func ownedVPCListRequests(t *testing.T, fake *fakeserver.Fake) int {
	t.Helper()
	path := "/v1/regions/" + formalRegion + "/projects/" + formalProject + "/networking/vpcs"
	return fakeRequestCount(t, fake, http.MethodGet, path)
}

func fakeRequestCount(t *testing.T, fake *fakeserver.Fake, method, path string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
		fake.URL+"/_harness/requests?method="+url.QueryEscape(method)+"&path="+url.QueryEscape(path), nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+fake.Secrets["FAKE_OWNER_TOKEN"])
	resp, err := (&http.Client{Transport: testTransport(t)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("request count answered HTTP %d", resp.StatusCode)
	}
	var body struct{ Count int }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body.Count
}

func TestClusterCreateWaitsForItsOwnedVPC(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCClusterRun(t, fake, "vpc-late", time.Minute)
	created := createOwnedVPCCluster(t, run, fake, 2)

	if len(created.diags) != 0 {
		t.Fatalf("create diagnostics, want none:\n%s", protoDiagText(created.diags))
	}
	if got := ownedVPCFromState(t, created.state); got == nil || *got != "vpc-vpc-late" {
		t.Errorf("vpc = %v, want vpc-vpc-late", got)
	}
	if got := ownedVPCListRequests(t, fake); got != 3 {
		t.Errorf("owned-VPC lists = %d, want the two empty answers and one visible answer", got)
	}
}

func TestClusterCreateWarnsWhenItsOwnedVPCStaysMissing(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCClusterRun(t, fake, "vpc-missing", 30*time.Millisecond)
	created := createOwnedVPCCluster(t, run, fake, 100)

	if errs := diagnosticErrors(created.diags); len(errs) != 0 {
		t.Fatalf("create failed instead of keeping the cluster: %v", errs)
	}
	if created.state.IsNull() {
		t.Fatal("create dropped the cluster from state")
	}
	if got := ownedVPCFromState(t, created.state); got != nil {
		t.Errorf("vpc = %q, want null while the owned-VPC list stays empty", *got)
	}
	text := protoDiagText(created.diags)
	for _, want := range []string{"VPC", "`vpc` null", "ready to use", "Run apply again once the API lists the VPC"} {
		if !strings.Contains(text, want) {
			t.Errorf("warning does not contain %q:\n%s", want, text)
		}
	}
	if got := ownedVPCListRequests(t, fake); got < 2 {
		t.Errorf("owned-VPC lists = %d, want retries until the injected bound", got)
	}
}

func TestClusterVPCWarningOmitsErrorFollowedBySuccessfulLists(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/test/networking/vpcs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch lists.Add(1) {
		case 1:
			writeTestJSON(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": 500, "message": "first cluster VPC list failure",
			}})
		case 2:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}})
		default:
			cancel()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	uid := k0rdent.VPCClusterIDFilter(identityHeld)
	out, diags := ownedVPCAfterCreate(ctx, ownedVPCLookup{meta: meta, target: clusterTarget{region: "test", project: "test"},
		ownerKind: nameCluster, ownerID: "c1", kind: k0rdent.VPCOwnerKindCluster, uid: uid})
	if diags.HasError() || !out.IsNull() || lists.Load() != 3 {
		t.Fatalf("lists=%d vpc=%q error=%v; want three lists and a null VPC without an error", lists.Load(), out.ValueString(), diags.HasError())
	}
	want := `The cluster's VPC was not visible after create
The cluster "c1" settled, but the post-create wait was interrupted before the VPC was listed. The cluster is ready to use, and state keeps it with ` + "`vpc`" + ` null. Run apply again to check for the VPC. Only once the API lists it can Terraform create resources that use ` + "`vpc`" + `. An empty list leaves it null.
`
	if text := diagText(diags); text != want {
		t.Errorf("cluster diagnostics after successful empty lists:\n--- got ---\n%s--- want ---\n%s", text, want)
	}
}

func TestClusterVPCWarningReportsLastCompletedList(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/test/networking/vpcs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch lists.Add(1) {
		case 1:
			writeTestJSON(t, w, http.StatusInternalServerError, map[string]any{"error": map[string]any{
				"code": 500, "message": "first cluster VPC list failure",
			}})
		case 2:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}})
		default:
			cancel()
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	uid := k0rdent.VPCClusterIDFilter(identityHeld)
	out, diags := ownedVPCAfterCreate(ctx, ownedVPCLookup{meta: meta, target: clusterTarget{region: "test", project: "test"},
		ownerKind: nameCluster, ownerID: "c1", kind: k0rdent.VPCOwnerKindCluster, uid: uid})
	if diags.HasError() || !out.IsNull() || lists.Load() != 3 {
		t.Fatalf("lists=%d vpc=%q error=%v; want three lists and a null VPC without an error", lists.Load(), out.ValueString(), diags.HasError())
	}
	want := `The cluster's VPC was not visible after create
The cluster "c1" settled, but the post-create wait was interrupted before the VPC was listed. The cluster is ready to use, and state keeps it with ` + "`vpc`" + ` null. Run apply again to check for the VPC. Only once the API lists it can Terraform create resources that use ` + "`vpc`" + `. An empty list leaves it null.
`
	if text := diagText(diags); text != want {
		t.Errorf("cluster diagnostics after the third list was cut off:\n--- got ---\n%s--- want ---\n%s", text, want)
	}

	t.Run("window end keeps the not-visible wording", testClusterVPCWarningWindowEnd)
}

type vpcListDeadline struct {
	context.Context
	done chan struct{}
}

func (c vpcListDeadline) Done() <-chan struct{} { return c.done }

func (c vpcListDeadline) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func testClusterVPCWarningWindowEnd(t *testing.T) {
	done := make(chan struct{})
	ctx := vpcListDeadline{Context: t.Context(), done: done}
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/test/networking/vpcs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		switch lists.Add(1) {
		case 1, 2:
			writeTestJSON(t, w, http.StatusOK, map[string]any{"vpcs": []any{}})
		default:
			close(done)
			<-r.Context().Done()
		}
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = time.Hour
	meta.Wait.OwnedVPCInterval = time.Millisecond
	uid := k0rdent.VPCClusterIDFilter(identityHeld)
	out, diags := ownedVPCAfterCreate(ctx, ownedVPCLookup{meta: meta, target: clusterTarget{region: "test", project: "test"},
		ownerKind: nameCluster, ownerID: "c1", kind: k0rdent.VPCOwnerKindCluster, uid: uid})
	if diags.HasError() || !out.IsNull() || lists.Load() != 3 {
		t.Fatalf("lists=%d vpc=%q error=%v; want a window ending on list three", lists.Load(), out.ValueString(), diags.HasError())
	}
	want := `The cluster's VPC was not visible after create
The cluster "c1" settled, but no VPC was listed when the post-create wait ended. The cluster is ready to use, and state keeps it with ` + "`vpc`" + ` null. Run apply again once the API lists the VPC: it reads the VPC's id and creates anything that uses ` + "`vpc`" + `. An empty list leaves it null.
`
	if text := diagText(diags); text != want {
		t.Errorf("cluster diagnostics after the window ended:\n--- got ---\n%s--- want ---\n%s", text, want)
	}
}

func configureAdoptOnlyOwnedVPCCluster(t *testing.T, run *protocolRun) {
	t.Helper()
	var values map[string]tftypes.Value
	if err := run.config.As(&values); err != nil {
		t.Fatal(err)
	}
	values[adoptOnlyAttribute] = tftypes.NewValue(tftypes.Bool, true)
	values[onCreateTimeoutAttribute] = str(createTimeoutKeeps)
	run.config = tftypes.NewValue(run.obj, values)
}

func TestClusterAdoptOnlyDoesNotWaitForItsOwnedVPC(t *testing.T) {
	const id = "vpc-adopt-only"
	fake := startLifecycleFake(t)
	seedRun := ownedVPCClusterRun(t, fake, id, 40*time.Millisecond)
	seed := createOwnedVPCCluster(t, seedRun, fake, 0)
	if errs := diagnosticErrors(seed.diags); len(errs) != 0 {
		t.Fatalf("seed create failed: %v", errs)
	}

	run := ownedVPCClusterRun(t, fake, id, 40*time.Millisecond)
	configureAdoptOnlyOwnedVPCCluster(t, run)
	before := ownedVPCListRequests(t, fake)
	if code := fakeserver.SetEmptyOwnedVPCLists(fake.URL, fake.Secrets["FAKE_OWNER_TOKEN"], 100); code != http.StatusNoContent {
		t.Fatalf("arming empty adopt-only lists answered HTTP %d", code)
	}
	held, proof := importProtocolCluster(t, run, formalRegion+"/"+formalProject+"/"+id)
	planned := run.plan(held, proof)
	adopted := run.apply(t.Context(), held, planned)
	conforms(t, planned.state, adopted.state)

	if errs := diagnosticErrors(adopted.diags); len(errs) != 0 {
		t.Fatalf("adoption failed: %v", errs)
	}
	if got := ownedVPCFromState(t, adopted.state); got != nil {
		t.Errorf("vpc = %q, want null from the empty adopt-only lookup", *got)
	}
	if got := ownedVPCListRequests(t, fake); got != before+1 {
		t.Errorf("owned-VPC lists during adopt-only = %d, want one lookup and no wait", got-before)
	}
	if text := protoDiagText(adopted.diags); strings.Contains(text, "VPC was not visible") {
		t.Errorf("adopt-only warned that its VPC was not visible:\n%s", text)
	}
}

func TestClusterCreateTokenAdoptionWaitsForItsOwnedVPC(t *testing.T) {
	// Use a virtual clock so host scheduling and loopback I/O cannot consume
	// the 40 ms budget before the VPC is listed.
	synctest.Test(t, checkOwnedVPCAdoption)
}

type adoptedVPCAPI struct {
	t          *testing.T
	cluster    http.Handler
	uid, vpcID string
	lists      int
}

func (a *adoptedVPCAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/ssh-access"):
		writeTestJSON(a.t, w, http.StatusOK, []any{})
		return
	case r.URL.Path != "/v1/regions/test/projects/elsewhere/networking/vpcs":
		a.cluster.ServeHTTP(w, r)
		return
	}
	if got := r.URL.Query().Get("clusterId"); r.Method != http.MethodGet || got != a.uid {
		a.t.Errorf("VPC lookup = %s for %q, want GET for adopted UID %q", r.Method, got, a.uid)
	}
	a.lists++
	rows := []any{}
	if a.lists > 2 {
		rows = append(rows, map[string]any{"id": a.vpcID, "state": "active"})
	}
	writeJSON(w, map[string]any{"vpcs": rows, "totalCount": len(rows)})
}

func checkOwnedVPCAdoption(t *testing.T) {
	const token, vpcID = "owned-vpc-adoption", "vpc-c1"
	const window = 40 * time.Millisecond
	fixture := pendingKinds()["cluster"]
	platform := hardwarePlatform(t, "cluster")
	platform.settle()
	platform.body["tags"] = map[string]string{createTokenTag(): token}
	uid, ok := platform.body["uid"].(string)
	if !ok || uid == "" {
		t.Fatalf("hardware platform cluster uid = %#v, want a non-empty string", platform.body["uid"])
	}
	api := &adoptedVPCAPI{t: t, cluster: platform.handler(), uid: uid, vpcID: vpcID}
	configured := &ownedVPCWaitProvider{
		t: t, window: window, interval: 5 * time.Millisecond, pollInterval: 5 * time.Minute,
		aiProvider: &aiProvider{version: "test", lookupEnv: envMap(saEnv(nil))},
		handler:    api,
	}
	config := fixture.plan(t, fixture.build(&Meta{}))
	config[createTokenAttribute] = str(token)
	run := newProtocolRunWithProvider(t, "http://127.0.0.1", clusterResourceSuffix, config,
		map[string]string{"create": "2s"}, configured)
	null := tftypes.NewValue(run.obj, nil)
	planned := run.plan(null, nil)
	api.lists = 0
	started := time.Now()
	adopted := run.apply(t.Context(), null, planned)
	if errs := diagnosticErrors(adopted.diags); len(errs) != 0 {
		t.Fatalf("adoption failed: %v", errs)
	}
	conforms(t, planned.state, adopted.state)
	if got := platform.sent(http.MethodPost, "/compute/clusters"); got != 0 {
		t.Errorf("cluster creates during adoption = %d, want none", got)
	}
	if got := stringFromState(t, adopted.state, "uid"); got == nil || *got != uid {
		t.Errorf("uid = %v, want the existing cluster's UID %q", got, uid)
	}
	if got := ownedVPCFromState(t, adopted.state); got == nil || *got != vpcID {
		t.Errorf("vpc = %v, want %s", got, vpcID)
	}
	if api.lists != 3 {
		t.Errorf("VPC lists = %d, want two empty answers and one visible answer", api.lists)
	}
	if elapsed := time.Since(started); elapsed <= 0 || elapsed >= window {
		t.Errorf("VPC lookup took %s, want a retry within %s", elapsed, window)
	}
	if text := protoDiagText(adopted.diags); strings.Contains(text, "VPC was not visible") {
		t.Errorf("adoption warned despite recording its VPC:\n%s", text)
	}
}

func TestClusterReadbackWithNonActiveStateDoesNotWaitForItsOwnedVPC(t *testing.T) {
	var lists atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/regions/test/projects/test/networking/vpcs" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		lists.Add(1)
		writeTestJSON(t, w, http.StatusOK, map[string]any{"items": []any{}})
	}))
	t.Cleanup(server.Close)

	meta := testClusterMeta(t, server.URL, time.Second)
	meta.Wait.OwnedVPCWindow = 30 * time.Millisecond
	meta.Wait.OwnedVPCInterval = time.Millisecond
	r := withMeta(&clusterResource{}, meta)
	uid := uuid.MustParse(identityHeld)
	target := clusterTarget{region: "test", project: "test"}
	observed := cluster.FromWire(k0rdent.Cluster{
		Id: "c1", Uid: &uid, State: ptr(k0rdent.ClusterStateFailed),
	})
	got, found, diags := r.projectAnswer(t.Context(), clusterAnswer{
		target:  target,
		kind:    clusterSame,
		cluster: &observed,
	}, clusterModel{}, clusterAnswerProjection{phase: "readback", action: "read the cluster", waitVPC: true}, memPrivate{})

	if !found {
		t.Fatal("readback dropped the failed cluster")
	}
	if got.State.ValueString() != "failed" {
		t.Errorf("state = %q, want failed", got.State.ValueString())
	}
	if got := lists.Load(); got != 1 {
		t.Errorf("owned-VPC lists during failed readback = %d, want one lookup and no wait", got)
	}
	if len(diags) != 0 {
		t.Fatalf("failed readback diagnostics, want none: %v", diags)
	}
}

func TestClusterReadDoesNotWaitForItsOwnedVPC(t *testing.T) {
	fake := startLifecycleFake(t)
	run := ownedVPCClusterRun(t, fake, "vpc-read-once", time.Minute)
	created := createOwnedVPCCluster(t, run, fake, 0)
	if got := ownedVPCFromState(t, created.state); got == nil {
		t.Fatal("seed create has no VPC")
	}
	if code := fakeserver.SetEmptyOwnedVPCLists(fake.URL, fake.Secrets["FAKE_OWNER_TOKEN"], 100); code != http.StatusNoContent {
		t.Fatalf("arming an empty read answered HTTP %d", code)
	}

	before := ownedVPCListRequests(t, fake)
	state, _ := run.read(created.state, created.private)
	if got := ownedVPCListRequests(t, fake); got != before+1 {
		t.Errorf("owned-VPC lists during read = %d, want 1", got-before)
	}
	if got := ownedVPCFromState(t, state); got != nil {
		t.Errorf("vpc = %q, want null from the empty read", *got)
	}
}
