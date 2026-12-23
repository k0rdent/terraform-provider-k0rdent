package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

// The platform names a compute 409's cause differently by API version. v1.3
// answers some refusals with no reason and puts the rest on details[] only.
// From v1.4 every compute 409 names a reason, at the top level and on its one
// details[] entry, and a refusal that clears by itself is CONFLICT_STATE or
// CONFLICT_VERSION. The bodies here are each version's shape, from its
// contract's examples.

// conflictV13 is a v1.3 409: reason, when there is one, on details[] only.
func conflictV13(reason string) string {
	if reason == "" {
		return `{"error":{"code":409,"message":"conflict: refused","requestId":"req-1"}}`
	}
	return fmt.Sprintf(`{"error":{"code":409,"message":"conflict: refused","requestId":"req-1",`+
		`"details":[{"reason":%q,"message":"conflict: refused"}]}}`, reason)
}

// conflictV14 is a v1.4 409: reason at the top level and on details[].
func conflictV14(reason string) string {
	return fmt.Sprintf(`{"error":{"code":409,"message":"conflict: refused","requestId":"req-1","reason":%q,`+
		`"details":[{"reason":%q,"message":"conflict: refused"}]}}`, reason, reason)
}

// topLevelOnly is a 409 with its reason at the top level alone, as
// PROJECT_REGION_MISMATCH and QUOTA_UNASSIGNED are in both versions.
func topLevelOnly(reason string) string {
	return fmt.Sprintf(`{"error":{"code":409,"message":"conflict: refused","requestId":"req-1","reason":%q}}`, reason)
}

func conflictError(body string) *k0rdent.APIError {
	return k0rdent.NewAPIError(answer(http.StatusConflict, "", body), []byte(body))
}

// A cluster scale refused while its quota accounting settles, or by another
// operation that started first, is resent while it's active, creating or updating.
// v1.3 answers both with no reason, v1.4 with CONFLICT_STATE and
// CONFLICT_VERSION. Every other reason is the answer.
func TestScaleMayRetryOnEitherVersion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		state      k0rdent.ClusterState
		want       bool
	}{
		{"v1.3 no reason", conflictV13(""), "active", true},
		{"v1.4 CONFLICT_STATE", conflictV14("CONFLICT_STATE"), "active", true},
		{"v1.4 CONFLICT_VERSION", conflictV14("CONFLICT_VERSION"), "active", true},
		{"v1.4 CONFLICT_STATE on a busy cluster", conflictV14("CONFLICT_STATE"), "updating", true},
		{"v1.4 CONFLICT_STATE on a failed cluster", conflictV14("CONFLICT_STATE"), "failed", false},
		{"v1.4 QUOTA_EXCEEDED", conflictV14("QUOTA_EXCEEDED"), "active", false},
		{"QUOTA_UNASSIGNED", topLevelOnly("QUOTA_UNASSIGNED"), "active", false},
		{"PROJECT_REGION_MISMATCH", topLevelOnly("PROJECT_REGION_MISMATCH"), "active", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := scaleMayRetry(conflictError(tc.body), func() (k0rdent.ClusterState, bool) { return tc.state, true })
			if got != tc.want {
				t.Errorf("retry = %v, want %v", got, tc.want)
			}
		})
	}
}

// The scale itself, refused once while the cluster reads active, goes through
// on the resend in either version's words.
func TestAScaleRefusedWhileTheClusterSettlesIsSentAgain(t *testing.T) {
	for name, body := range map[string]string{
		"v1.3 no reason":        conflictV13(""),
		"v1.4 CONFLICT_STATE":   conflictV14("CONFLICT_STATE"),
		"v1.4 CONFLICT_VERSION": conflictV14("CONFLICT_VERSION"),
	} {
		t.Run(name, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, state: "active", workers: 2, settlingScales: 1, settlingScaleBody: body}
			if resp := runUpgrade(t, api, 1, 3); resp.Diagnostics.HasError() {
				t.Fatalf("update: %v", resp.Diagnostics.Errors())
			}
			if got := fmt.Sprint(api.calls); got != "[scale 3 scale 3]" {
				t.Errorf("calls = %s, want the scale sent twice", got)
			}
		})
	}
}

// An instance group scale refused while another operation runs, or while its
// quota accounting settles, is the wait the group's state then decides. v1.3
// answers both with CONFLICT_IN_USE on details[], v1.4 with CONFLICT_IN_USE
// and CONFLICT_STATE at the top level too. A pool's or the quota's refusal is
// the answer.
func TestIsLifecycleConflictOnEitherVersion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"v1.3 no reason", conflictV13(""), true},
		{"v1.3 CONFLICT_IN_USE", conflictV13("CONFLICT_IN_USE"), true},
		{"v1.4 CONFLICT_IN_USE", conflictV14("CONFLICT_IN_USE"), true},
		{"v1.4 CONFLICT_STATE", conflictV14("CONFLICT_STATE"), true},
		{"v1.4 QUOTA_EXCEEDED", conflictV14("QUOTA_EXCEEDED"), false},
		{"QUOTA_UNASSIGNED", topLevelOnly("QUOTA_UNASSIGNED"), false},
		{"POOL_EMPTY", conflictV13("POOL_EMPTY"), false},
		{"RESERVATION_RELEASED", conflictV13("RESERVATION_RELEASED"), false},
		{"PROJECT_REGION_MISMATCH", topLevelOnly("PROJECT_REGION_MISMATCH"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isLifecycleConflict(conflictError(tc.body)); got != tc.want {
				t.Errorf("lifecycle conflict = %v, want %v", got, tc.want)
			}
		})
	}
}

// A storage raise refused while the cluster isn't active, while an earlier
// size change settles, or by a concurrent writer, is sent again once the
// cluster settles. v1.3 answers these with no reason, v1.4 with
// CONFLICT_STATE and CONFLICT_VERSION.
func TestUnsettledRaiseOnEitherVersion(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"v1.3 no reason", conflictV13(""), true},
		{"v1.4 CONFLICT_STATE", conflictV14("CONFLICT_STATE"), true},
		{"v1.4 CONFLICT_VERSION", conflictV14("CONFLICT_VERSION"), true},
		{"v1.4 QUOTA_EXCEEDED", conflictV14("QUOTA_EXCEEDED"), false},
		{"v1.4 CONFLICT_IMMUTABLE", conflictV14("CONFLICT_IMMUTABLE"), false},
		{"QUOTA_UNASSIGNED", topLevelOnly("QUOTA_UNASSIGNED"), false},
		{"PROJECT_REGION_MISMATCH", topLevelOnly("PROJECT_REGION_MISMATCH"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := []byte(tc.body)
			if got := unsettledRaise(answer(http.StatusConflict, "", tc.body), body); got != tc.want {
				t.Errorf("unsettled = %v, want %v", got, tc.want)
			}
		})
	}
}

// The raise itself, refused once in v1.4's words, goes through on the resend.
func TestARaiseRefusedWithV14sReasonIsSentAgain(t *testing.T) {
	for _, reason := range []string{"CONFLICT_STATE", "CONFLICT_VERSION"} {
		t.Run(reason, func(t *testing.T) {
			api := &upgradeAPI{bound: 1, workers: 2, state: "active", ceiling: 100, busyRaises: 1,
				busyRaiseBody: conflictV14(reason)}
			resp := runRaise(t, api, 250)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			if got := strings.Join(api.calls, " "); got != "storage 250 storage 250" {
				t.Errorf("calls = %q, want the raise sent twice", got)
			}
		})
	}
}

// A file store update that meets a store still settling its capacity or its
// quota accounting is sent once more, whichever version's reason says so:
// v1.3's CONFLICT_IN_USE or v1.4's CONFLICT_STATE.
func TestFileStoreUpdateSendsOnceMoreWhileAnActiveStoreSettles(t *testing.T) {
	for name, body := range map[string]string{
		"v1.3 CONFLICT_IN_USE": conflictV13("CONFLICT_IN_USE"),
		"v1.4 CONFLICT_STATE":  conflictV14("CONFLICT_STATE"),
	} {
		t.Run(name, func(t *testing.T) {
			b := newBusyStore(t, 0)
			b.inUseWhileActive = 1
			b.activeRefusal = body
			if _, errs := updateBusyStore(t, b, time.Minute); len(errs) > 0 {
				t.Fatalf("Update: %v", errs)
			}
			if got := len(b.api.etags()); got != 2 {
				t.Errorf("%d PATCHes, want the refused one and the resend", got)
			}
		})
	}
}

// refuseCreate makes the first n cluster creates answer body and make
// nothing, as a create that lost a race or met an unsettled dependency does.
func refuseCreate(api *clusterAPI, n int, body string) {
	api.answer = func(sent int, id string, w http.ResponseWriter) bool {
		if sent > n {
			return false
		}
		delete(api.tags, id)
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(body)); err != nil {
			api.t.Errorf("write: %v", err)
		}
		return true
	}
}

// A cluster create that lost a race made nothing, and the contract says to
// send it again: v1.3 answers that CONFLICT_VERSION on details[] only, v1.4
// at the top level too.
func TestAClusterCreateThatLostARaceIsSentAgain(t *testing.T) {
	for name, body := range map[string]string{
		"v1.3": conflictV13("CONFLICT_VERSION"),
		"v1.4": conflictV14("CONFLICT_VERSION"),
	} {
		t.Run(name, func(t *testing.T) {
			api := newClusterAPI(t)
			refuseCreate(api, 1, body)
			resp := createCluster(t, api.serve(), "c1")
			if resp.Diagnostics.HasError() {
				t.Fatalf("Create: %v", resp.Diagnostics.Errors())
			}
			if len(api.sent) != 2 || stateID(t, resp.State) != "c1" {
				t.Errorf("creates sent = %v, state id %q, want two sends and c1", api.sent, stateID(t, resp.State))
			}
		})
	}
}

// One that keeps losing stops after createAttempts sends with the platform's
// answer, and records nothing.
func TestAClusterCreateThatKeepsLosingARaceStops(t *testing.T) {
	api := newClusterAPI(t)
	refuseCreate(api, 1<<30, conflictV14("CONFLICT_VERSION"))
	resp := createCluster(t, api.serve(), "c1")
	if !resp.Diagnostics.HasError() {
		t.Fatal("a create refused every time reported success")
	}
	if len(api.sent) != createAttempts {
		t.Errorf("creates sent = %d, want %d", len(api.sent), createAttempts)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("state was written: %v", resp.State.Raw)
	}
}

// A cluster create refused for a state no resend clears, a project being
// deleted, an address pool that isn't active or a security group being
// deleted, is reported at once. v1.4 names it CONFLICT_STATE, and the error
// says what to do about each. v1.3 answers the project case with no reason,
// and gets the platform's message alone.
func TestAClusterCreateRefusedForAStateIsReportedWithWhatToDo(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		advice bool
	}{
		"v1.3 no reason":      {conflictV13(""), false},
		"v1.4 CONFLICT_STATE": {conflictV14("CONFLICT_STATE"), true},
	} {
		t.Run(name, func(t *testing.T) {
			api := newClusterAPI(t)
			refuseCreate(api, 1<<30, tc.body)
			resp := createCluster(t, api.serve(), "c1")
			errs := resp.Diagnostics.Errors()
			if len(errs) == 0 {
				t.Fatal("a refused create reported success")
			}
			if len(api.sent) != 1 {
				t.Errorf("creates sent = %d, want 1", len(api.sent))
			}
			detail := errs[0].Detail()
			for _, want := range []string{"another project", "`" + ResourceName(addressPoolsDataSourceSuffix) + "`",
				"`security_groups`"} {
				if strings.Contains(detail, want) != tc.advice {
					t.Errorf("says %q = %v, want %v:\n%s", want, !tc.advice, tc.advice, detail)
				}
			}
		})
	}
}

// groupCreatePlatform answers the first `refuse` creates of instance group
// "pig" with refusal, which makes nothing, then creates it active.
type groupCreatePlatform struct {
	mu      sync.Mutex
	refuse  int
	refusal string
	posts   int
	created bool
}

func (p *groupCreatePlatform) serve(t *testing.T) *httptest.Server {
	made := deletingGroupBody("active")
	made["uid"] = "00000000-0000-4000-8000-0000000000dd"
	group, err := json.Marshal(made)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		status, body := http.StatusOK, string(group)
		switch {
		case r.Method == http.MethodPost:
			p.posts++
			if p.posts <= p.refuse {
				status, body = http.StatusConflict, p.refusal
			} else {
				status, p.created = http.StatusCreated, true
			}
		case strings.HasSuffix(r.URL.Path, "/instance-groups/pig") && !p.created:
			status, body = http.StatusNotFound, `{"error":{"code":404,"message":"not found","requestId":"req-2"}}`
		}
		w.WriteHeader(status)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("write: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func createGroup(t *testing.T, p *groupCreatePlatform) (resource.CreateResponse, int) {
	t.Helper()
	r := withMeta(&instanceGroupResource{}, testClusterMeta(t, p.serve(t).URL, time.Minute))
	planRaw, s := testValue(t, r, with(opsGroup("active"), map[string]tftypes.Value{
		"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
	}))
	resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(planRaw.Type(), nil), Schema: s.Schema}}
	freshPrivate(t, &resp.Private, nil)
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Raw: planRaw, Schema: s.Schema}}, &resp)
	p.mu.Lock()
	defer p.mu.Unlock()
	return resp, p.posts
}

// An instance group create that lost a race to an address pool's change made
// nothing, and v1.4's contract says to retry it.
func TestAnInstanceGroupCreateThatLostARaceIsSentAgain(t *testing.T) {
	resp, posts := createGroup(t, &groupCreatePlatform{refuse: 1, refusal: conflictV14("CONFLICT_VERSION")})
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create: %v", resp.Diagnostics.Errors())
	}
	if posts != 2 {
		t.Errorf("creates sent = %d, want 2", posts)
	}
}

// An instance group create refused because an address pool isn't active is
// reported at once, with what to do.
func TestAnInstanceGroupCreateRefusedForAStateIsReportedWithWhatToDo(t *testing.T) {
	resp, posts := createGroup(t, &groupCreatePlatform{refuse: 1 << 30, refusal: conflictV14("CONFLICT_STATE")})
	errs := resp.Diagnostics.Errors()
	if len(errs) == 0 {
		t.Fatal("a refused create reported success")
	}
	if posts != 1 {
		t.Errorf("creates sent = %d, want 1", posts)
	}
	if want := "`" + ResourceName(addressPoolsDataSourceSuffix) + "`"; !strings.Contains(errs[0].Detail(), want) {
		t.Errorf("doesn't name %s:\n%s", want, errs[0].Detail())
	}
}

// A create refused CONFLICT_VERSION whose id then reads as taken by something
// this create can't prove is its own isn't sent again: it's reported as the
// name in use it is.
func TestACreateThatLostARaceIsNotSentAgainWhenTheIDReadsTaken(t *testing.T) {
	api := newClusterAPI(t)
	api.answer = func(_ int, id string, w http.ResponseWriter) bool {
		api.tags[id] = nil // there, without this create's token
		w.WriteHeader(http.StatusConflict)
		if _, err := w.Write([]byte(conflictV14("CONFLICT_VERSION"))); err != nil {
			t.Errorf("write: %v", err)
		}
		return true
	}
	resp := createCluster(t, api.serve(), "c1")
	assertRefusedWithImport(t, resp.Diagnostics, "terraform import <address> test/test/c1")
	if len(api.sent) != 1 {
		t.Errorf("creates sent = %d, want 1", len(api.sent))
	}
}

// One whose id can't be read back isn't sent again either: nothing says the
// refused create made nothing.
func TestACreateThatLostARaceIsNotSentAgainWhenTheReadFails(t *testing.T) {
	api := newClusterAPI(t)
	api.readsFail = true
	refuseCreate(api, 1<<30, conflictV14("CONFLICT_VERSION"))
	resp := createCluster(t, api.serve(), "c1")
	if !resp.Diagnostics.HasError() {
		t.Fatal("a refused create reported success")
	}
	if len(api.sent) != 1 {
		t.Errorf("creates sent = %d, want 1", len(api.sent))
	}
}

// Exercise the resource entry points so dropping either resource's wait
// configuration cannot silently fall back to the default poll interval.
func TestCreateRetriesUseConfiguredPollInterval(t *testing.T) {
	for _, kind := range []string{"cluster", "instance group"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const interval = 7 * time.Millisecond
				var posts []time.Time
				client := testHandlerClient(t, http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method == http.MethodGet {
						writeTestError(t, w, http.StatusNotFound, "not found")
						return
					}
					posts = append(posts, time.Now())
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusConflict)
					if _, err := w.Write([]byte(conflictV14(conflictVersion))); err != nil {
						t.Error(err)
					}
				}))
				meta := &Meta{Client: client, Region: "test", Project: "test",
					Wait: waitConfig{Timeout: time.Minute, Interval: interval}}
				var r resource.Resource
				var plan tfsdk.Plan
				if kind == "cluster" {
					r = withMeta(&clusterResource{}, meta)
					plan = tfsdk.Plan(testClusterState(t, "c1", "/v1/regions/test/compute/cluster-types/test"))
				} else {
					r = withMeta(&instanceGroupResource{}, meta)
					raw, s := testValue(t, r, with(opsGroup("active"), map[string]tftypes.Value{
						"state": tftypes.NewValue(tftypes.String, tftypes.UnknownValue),
					}))
					plan = tfsdk.Plan{Raw: raw, Schema: s.Schema}
				}
				resp := resource.CreateResponse{State: tfsdk.State{Raw: tftypes.NewValue(plan.Raw.Type(), nil), Schema: plan.Schema}}
				freshPrivate(t, &resp.Private, nil)
				r.Create(t.Context(), resource.CreateRequest{Plan: plan}, &resp)
				if len(posts) != 3 || !resp.Diagnostics.HasError() || !strings.Contains(diagText(resp.Diagnostics), conflictVersion) {
					t.Fatalf("posts=%d, want three refused attempts: %s", len(posts), diagText(resp.Diagnostics))
				}
				first, second := posts[1].Sub(posts[0]), posts[2].Sub(posts[1])
				if first > interval || second > 2*interval || first+second == 0 {
					t.Errorf("retry pauses %s, %s exceed %s, %s or both missing", first, second, interval, 2*interval)
				}
			})
		})
	}
}

// raceCreate is a converging create whose first `refuse` sends lose a race,
// with the pauses between sends recorded rather than slept.
func raceCreate(refuse int, sleepErr error) (convergingCreate, *int, *[]time.Duration) {
	sends, pauses := 0, []time.Duration{}
	c := convergingCreate{
		key: createKey{id: "c1"}, kind: "cluster", what: "create the cluster",
		resourceName: ResourceName(clusterResourceSuffix), importID: func(id string) string { return id },
		send: func(context.Context) createAnswer {
			sends++
			if sends <= refuse {
				body := conflictV14("CONFLICT_VERSION")
				return createAnswer{resp: answer(http.StatusConflict, "", body), body: []byte(body)}
			}
			return answerCreated("c1")
		},
		lookup:    func(context.Context, string) createLookup { return createLookup{} },
		retryOn:   []string{conflictVersion},
		retryWait: waitConfig{Interval: time.Second},
		sleep: func(_ context.Context, d time.Duration) error {
			pauses = append(pauses, d)
			return sleepErr
		},
	}
	return c, &sends, &pauses
}

// Each resend waits first, as busyRetry does: up to one poll interval before
// the first, doubling after.
func TestACreateThatLostARacePausesBeforeEachResend(t *testing.T) {
	c, sends, pauses := raceCreate(2, nil)
	outcome, _, diags := c.run(context.Background())
	if outcome != createDone || diags.HasError() {
		t.Fatalf("outcome %v, %v", outcome, diags)
	}
	if *sends != 3 || len(*pauses) != 2 {
		t.Fatalf("sends = %d, pauses = %v, want 3 sends and a pause before each resend", *sends, *pauses)
	}
	if (*pauses)[0] > time.Second || (*pauses)[1] > 2*time.Second {
		t.Errorf("pauses = %v, want at most 1s, then at most 2s", *pauses)
	}
}

// A pause the timeout or an interrupt ends sends nothing more, and reports
// the refusal.
func TestACreateWhosePauseEndsReportsTheRefusal(t *testing.T) {
	c, sends, _ := raceCreate(1, context.Canceled)
	outcome, _, diags := c.run(context.Background())
	if outcome != createFailed || !diags.HasError() {
		t.Fatalf("outcome %v, %v, want a failure", outcome, diags)
	}
	if *sends != 1 {
		t.Errorf("sends = %d, want 1", *sends)
	}
	if detail := diags.Errors()[0].Detail(); !strings.Contains(detail, "CONFLICT_VERSION") {
		t.Errorf("the refusal isn't reported:\n%s", detail)
	}
}

// A scale refused because another operation runs, as when a scale an
// interrupted apply sent lands just before this one, is waited out and sent
// again once the cluster settles, as an instance group's scale is.
func TestAScaleRefusedWhileAnotherRunsIsSentAgain(t *testing.T) {
	api := &upgradeAPI{bound: 1, state: "active", workers: 2, busyScales: 1}
	if resp := runUpgrade(t, api, 1, 3); resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics.Errors())
	}
	if len(api.calls) < 2 || slices.ContainsFunc(api.calls, func(c string) bool { return c != "scale 3" }) || api.workers != 3 {
		t.Errorf("calls = %v, workers %d: want the scale sent again until the cluster admits it", api.calls, api.workers)
	}
}
