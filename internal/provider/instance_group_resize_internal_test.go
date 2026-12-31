package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	resizeGroupPath   = "/v1/regions/test/projects/test/compute/instance-groups/pig"
	resizeHostsPath   = "/v1/regions/test/projects/test/compute/instances"
	resizeTypePath    = "/v1/regions/test/compute/cluster-types/r22-igt"
	resizeClusterType = resizeTypePath + "/versions/00000000-0000-4000-8000-000000000001"
)

type resizeHost struct{ id, uid, pool, state string }

// resizePlatform simulates one group in the v1.3.2 compute service. Each write
// to the group row updates updatedAt. The platform accepts scale requests only
// for active groups and checks each pool's current host count first.
type resizePlatform struct {
	t  *testing.T
	mu sync.Mutex

	uid, state, reason string
	revision, reads    int
	execution          int
	desired            map[string]int
	hosts              []resizeHost
	made               int
	gone               bool
	finish             func()

	outcome string // next scale result ("", "short", "short without a reason", "none", or "failed")
	leaving int    // hosts of the running release that the group's counts already leave out

	uncounted string // a pool whose live counts the platform never reports

	requests    int
	at          int                 // the request to interrupt, from 1
	interrupt   string              // see interrupted
	before      func(*http.Request) // runs before every request is served
	dead        bool
	kill        context.CancelFunc
	admitted    []string
	corrections int
	renamed     bool
	fewest      int // the fewest hosts the pool `hosts` ever held
	most        int
}

func newResizePlatform(t *testing.T, hosts int) *resizePlatform {
	t.Helper()
	f := &resizePlatform{t: t, uid: identityHeld, state: "active", desired: map[string]int{"hosts": hosts, "other": 1}}
	f.add("hosts", hosts, "running")
	f.add("other", 1, "running")
	f.fewest, f.most = hosts, hosts
	return f
}

func (f *resizePlatform) add(pool string, count int, state string) {
	for range count {
		f.made++
		uid := fmt.Sprintf("20000000-0000-4000-8000-%012d", f.made)
		f.hosts = append(f.hosts, resizeHost{id: "inst-" + strings.ReplaceAll(uid, "-", ""), uid: uid, pool: pool, state: state})
	}
}

func (f *resizePlatform) held(pool string) int {
	count := 0
	for _, host := range f.hosts {
		if host.pool == pool {
			count++
		}
	}
	return count
}

func (f *resizePlatform) remove(ids ...string) {
	f.hosts = slices.DeleteFunc(f.hosts, func(host resizeHost) bool { return slices.Contains(ids, host.id) })
	f.record()
}

func (f *resizePlatform) record() {
	f.fewest, f.most = min(f.fewest, f.held("hosts")), max(f.most, f.held("hosts"))
}

func (f *resizePlatform) start(finish func()) {
	f.execution++
	f.revision++
	f.state, f.reason, f.reads, f.finish = "updating", "", 0, finish
}

func (f *resizePlatform) settle() {
	if f.state != "updating" {
		return
	}
	f.state = "active"
	f.revision++
	if f.finish != nil {
		f.finish()
	}
	f.finish = nil
	f.record()
}

func (f *resizePlatform) group() map[string]any {
	body := deletingGroupBody(f.state)
	body["clusterType"] = resizeClusterType
	body["uid"] = f.uid
	body["updatedAt"] = time.Date(2026, 10, 11, 0, 0, f.revision, 0, time.UTC).Format(time.RFC3339Nano)
	if f.state == "updating" {
		body["executionId"] = fmt.Sprintf("op-%d", f.execution)
	}
	if f.reason != "" {
		body["stateReason"], body["stateMessage"] = f.reason, "the operation failed"
	}
	pools := []any{}
	for i, id := range []string{"hosts", "other"} {
		ready := 0
		for _, host := range f.hosts {
			if host.pool == id && host.state == "running" {
				ready++
			}
		}
		pool := map[string]any{"id": resizePoolUID(i), "nodePool": id, "desiredCount": f.desired[id]}
		if id != f.uncounted {
			pool["readyCount"], pool["notReadyCount"] = ready, f.held(id)-ready-f.leaving*(1-i)
		}
		pools = append(pools, pool)
	}
	body["nodePools"] = pools
	if f.renamed {
		body["displayName"] = "renamed"
	}
	return body
}

func resizePoolUID(i int) string { return fmt.Sprintf("30000000-0000-4000-8000-%012d", i) }

func (f *resizePlatform) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead {
		return nil, context.Canceled
	}
	f.requests++
	if f.before != nil {
		f.before(req)
	}
	hit := f.requests == f.at
	if hit && strings.HasSuffix(f.interrupt, "before") {
		return f.interrupted()
	}
	w := httptest.NewRecorder()
	f.serve(w, req)
	if hit {
		return f.interrupted()
	}
	return w.Result(), nil
}

func (f *resizePlatform) interrupted() (*http.Response, error) {
	if strings.HasPrefix(f.interrupt, "killed") {
		f.dead = true
		f.kill()
		return nil, context.Canceled
	}
	return nil, errors.New("connection reset by peer")
}

func (f *resizePlatform) serve(w *httptest.ResponseRecorder, req *http.Request) {
	switch {
	case strings.HasSuffix(req.URL.Path, "/networking/vpcs"):
		writeTestJSON(f.t, w, http.StatusOK, map[string]any{"items": []any{}})
	case req.Method == http.MethodGet && (req.URL.Path == resizeTypePath || req.URL.Path == resizeClusterType):
		writeTestJSON(f.t, w, http.StatusOK, map[string]any{
			"id": "r22-igt", "status": "available", "version": 1, "nodePools": []any{
				map[string]any{"id": "hosts", "role": "worker", "nodeCountMin": 0, "nodeCountMax": 8, "nodeCountDefault": 1},
				map[string]any{"id": "other", "role": "worker", "nodeCountMin": 0, "nodeCountMax": 8, "nodeCountDefault": 1},
			},
		})
	case f.gone:
		writeTestError(f.t, w, http.StatusNotFound, "not found")
	case req.Method == http.MethodGet && req.URL.Path == resizeGroupPath:
		if f.reads++; f.reads > 2 {
			f.settle()
		}
		writeTestJSON(f.t, w, http.StatusOK, f.group())
	case req.Method == http.MethodGet && req.URL.Path == resizeHostsPath:
		rows := []any{}
		for _, host := range f.hosts {
			rows = append(rows, map[string]any{
				"id": host.id, "uid": host.uid, "instanceGroupId": "pig", "instanceGroupUuid": f.uid, "nodePool": host.pool,
				"nodePoolUuid": resizePoolUID(slices.Index([]string{"hosts", "other"}, host.pool)),
				"selfLink":     resizeHostsPath + "/" + host.id, "state": host.state,
			})
		}
		writeTestJSON(f.t, w, http.StatusOK, map[string]any{"instances": rows})
	case req.Method == http.MethodDelete && req.URL.Path == resizeGroupPath:
		if f.state == "updating" {
			f.refuse(w, http.StatusConflict, "CONFLICT_IN_USE")
			return
		}
		f.gone = true
		w.WriteHeader(http.StatusAccepted)
	case req.Method == http.MethodPost && req.URL.Path == resizeGroupPath+"/scale":
		f.scale(w, req)
	case req.Method == http.MethodPatch && req.URL.Path == resizeGroupPath:
		f.renamed = true
		writeTestJSON(f.t, w, http.StatusOK, f.group())
	default:
		f.t.Errorf("unexpected request: %s %s", req.Method, req.URL)
		w.WriteHeader(http.StatusTeapot)
	}
}

func (f *resizePlatform) refuse(w http.ResponseWriter, status int, reason string) {
	writeTestJSON(f.t, w, status, map[string]any{"error": map[string]any{"code": status, "message": reason,
		"details": []any{map[string]any{"reason": reason, "message": reason}}}})
}

func (f *resizePlatform) scale(w http.ResponseWriter, req *http.Request) {
	raw, err := io.ReadAll(req.Body)
	var body struct {
		NodePools []struct {
			NodePool string
			Size     int
		}
		InstancesToDelete []string
	}
	if err != nil || json.Unmarshal(raw, &body) != nil || len(body.NodePools)+len(body.InstancesToDelete) == 0 {
		f.t.Errorf("bad scale %s: %v", raw, err)
	}
	if f.uid != identityHeld {
		f.t.Errorf("another group got the scale %s", raw)
	}
	if f.state != "active" {
		f.refuse(w, http.StatusConflict, "CONFLICT_IN_USE")
		return
	}
	outcome := f.outcome
	if len(body.InstancesToDelete) != 0 {
		if status, reason := f.releaseRefusal(body.InstancesToDelete); status != 0 {
			f.refuse(w, status, reason)
			return
		}
		f.desired["hosts"] = f.held("hosts") - len(body.InstancesToDelete)
		f.start(func() {
			if outcome == "failed" {
				f.reason = "INTERNAL"
				return
			}
			f.remove(body.InstancesToDelete...)
		})
	} else {
		for _, pool := range body.NodePools {
			held := f.held(pool.NodePool)
			if held == 0 && f.desired[pool.NodePool] == 0 {
				f.refuse(w, http.StatusConflict, "POOL_EMPTY")
				return
			}
			if f.desired[pool.NodePool] != held && pool.Size == held {
				f.desired[pool.NodePool] = held
				f.corrections++
				writeTestJSON(f.t, w, http.StatusOK, f.group())
				return
			}
			if f.desired[pool.NodePool] != held {
				f.refuse(w, http.StatusConflict, "POOL_COUNT_MISMATCH")
				return
			}
			if pool.Size <= held {
				f.refuse(w, http.StatusUnprocessableEntity, "INVALID_ARGUMENT")
				return
			}
		}
		for _, pool := range body.NodePools {
			f.desired[pool.NodePool] = pool.Size
		}
		f.start(func() { f.finishGrowth(outcome) })
	}
	f.outcome = ""
	f.admitted = append(f.admitted, string(raw))
	writeTestJSON(f.t, w, http.StatusOK, f.group())
}

func (f *resizePlatform) releaseRefusal(ids []string) (int, string) {
	for _, id := range ids {
		i := slices.IndexFunc(f.hosts, func(host resizeHost) bool { return host.id == id })
		if i < 0 {
			return http.StatusGone, "GONE"
		}
		if f.hosts[i].state != "not_provisioned" {
			return http.StatusConflict, "INSTANCES_NOT_DEPROVISIONED"
		}
	}
	return 0, ""
}

func (f *resizePlatform) finishGrowth(outcome string) {
	for pool, size := range f.desired {
		missing := size - f.held(pool)
		switch outcome {
		case "short", "short without a reason":
			missing--
		case "none":
			missing = 0
		}
		f.add(pool, max(0, missing), "running")
	}
	if outcome != "" && outcome != "short without a reason" {
		f.reason = "TIMEOUT"
	}
}

// revive starts a new provider run against the same platform.
func (f *resizePlatform) revive() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dead, f.at, f.before = false, 0, nil
}

// resizeCase is one interrupted apply, and everything after it until the
// group has its size.
type resizeCase struct {
	start, goal       int
	release           []int // indexes of the named hosts
	outcome           string
	at                int
	interrupt, change string
	savedPlan         bool
	renamed           bool // The plan also changes the display name, which goes out first.
}

func (c resizeCase) name() string {
	name := fmt.Sprintf("%d to %d %s/request %d %s/%s", c.start, c.goal, c.outcome, c.at, c.interrupt, c.change)
	if c.savedPlan {
		name += "/saved plan again"
	}
	return strings.ReplaceAll(name, " ", "-")
}

type resizeRun struct {
	*testing.T
	platform *resizePlatform
	config   *protocolRun
	want     int
	current  applied
}

func (c resizeCase) begin(t *testing.T) (*resizeRun, protoPlan) {
	t.Helper()
	f := newResizePlatform(t, c.start)
	f.outcome = c.outcome
	var names []string
	for _, i := range c.release {
		f.hosts[i].state = "not_provisioned"
		names = append(names, f.hosts[i].id)
	}
	run := groupProtocol(t, f, time.Minute)
	initial := run(groupConfig{sizes: map[string]int{"hosts": c.start}})
	state, private := initial.read(initial.config, nil)
	r := &resizeRun{T: t, platform: f, want: c.goal, current: applied{state: state, private: private},
		config: run(groupConfig{sizes: map[string]int{"hosts": c.goal}, release: names})}
	if c.renamed {
		r.config.config = withValues(t, r.config.config, map[string]tftypes.Value{nameDisplayName: str("renamed")})
	}
	return r, r.config.plan(state, private)
}

// interrupted applies plan and stops at the selected request. The test
// simulates a kill before state is saved by retaining the previous state.
func (r *resizeRun) interrupted(c resizeCase, plan protoPlan) applied {
	r.Helper()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	f := r.platform
	f.requests, f.at, f.interrupt, f.kill = 0, c.at, c.interrupt, cancel
	result := r.config.apply(ctx, r.current.state, plan)
	r.checkSuccess("interrupted", result)
	f.revive()
	if !strings.HasPrefix(c.interrupt, "killed") {
		r.current = result
	}
	return result
}

func (r *resizeRun) checkSuccess(step string, result applied) {
	r.Helper()
	f := r.platform
	if len(diagnosticErrors(result.diags)) == 0 && (f.state != "active" || f.held("hosts") != r.want) {
		r.Errorf("%s apply succeeded while the group is %s and holds %d of %d hosts", step, f.state, f.held("hosts"), r.want)
	}
}

// change is what the platform does between two runs.
func (f *resizePlatform) change(what string) {
	switch what {
	case "row written":
		f.revision++
	case "settled, row written":
		f.settle()
		f.revision++
	case "peer replaced":
		f.settle()
		i := slices.IndexFunc(f.hosts, func(host resizeHost) bool { return host.pool == "other" })
		f.hosts = slices.Delete(f.hosts, i, i+1)
		f.add("other", 1, "running")
		f.revision++
	}
}

// converge applies the same configuration until a plan has no changes.
func (r *resizeRun) converge() {
	r.Helper()
	for range 5 {
		state, private := r.config.read(r.current.state, r.current.private)
		plan, errs := r.config.tryPlan(state, private)
		if len(errs) != 0 || len(plan.replace) != 0 {
			r.Fatalf("plan blocked: %v, replaces %v", errs, plan.replace)
		}
		r.current = applied{state: state, private: private}
		if plan.state.Equal(state) {
			break
		}
		r.current = r.config.apply(r.Context(), state, plan)
		r.Logf("apply: %v", diagnosticErrors(r.current.diags))
		r.checkSuccess("plain", r.current)
	}
	f := r.platform
	if f.state != "active" || f.held("hosts") != r.want || f.held("other") != 1 {
		r.Fatalf("the group is %s and holds %d of %d hosts, admitted %v", f.state, f.held("hosts"), r.want, f.admitted)
	}
	if got := r.config.destroy(r.current.state, r.current.private); len(diagnosticErrors(got.diags)) != 0 || !f.gone {
		r.Fatalf("destroy: %v", diagnosticErrors(got.diags))
	}
}

func runResizeCase(t *testing.T, c resizeCase) {
	t.Helper()
	t.Run(c.name(), func(t *testing.T) {
		t.Parallel()
		r, plan := c.begin(t)
		f := r.platform
		named := map[string]bool{}
		for _, i := range c.release {
			named[f.hosts[i].id] = true
		}
		before := slices.Clone(f.hosts)
		prior := r.current.state
		r.interrupted(c, plan)
		f.change(c.change)
		if c.savedPlan {
			r.checkSuccess("saved plan", r.config.apply(t.Context(), prior, plan))
		}
		r.converge()
		if f.most > max(c.start, c.goal) || f.fewest < min(c.start, c.goal) {
			t.Errorf("the pool held from %d to %d hosts on the way from %d to %d", f.fewest, f.most, c.start, c.goal)
		}
		for _, host := range before {
			kept := slices.ContainsFunc(f.hosts, func(now resizeHost) bool { return now.id == host.id })
			if host.pool == "hosts" && kept == named[host.id] {
				t.Errorf("host %s: kept %t, named for release %t", host.id, kept, named[host.id])
			}
		}
		if wanted := 1; c.outcome == "" && len(f.admitted) != wanted {
			t.Errorf("admitted scales %v, want %d", f.admitted, wanted)
		}
	})
}

// TestInstanceGroupResizeRecoversFromEveryInterruption interrupts each request
// in a growth or release in three ways. It drops the request, drops its
// response, or simulates a kill before Terraform saves state.
func TestInstanceGroupResizeRecoversFromEveryInterruption(t *testing.T) {
	t.Parallel()
	for _, base := range []resizeCase{
		{start: 1, goal: 3}, {start: 1, goal: 3, outcome: "short"}, {start: 1, goal: 3, outcome: "none"},
		{start: 1, goal: 3, outcome: "short without a reason"},
		{start: 4, goal: 2, release: []int{1, 3}}, {start: 4, goal: 2, release: []int{1, 3}, outcome: "failed"},
	} {
		// An uninterrupted run counts the requests, and is a case itself.
		r, plan := base.begin(t)
		r.interrupted(base, plan)
		requests := r.platform.requests
		r.converge()
		if requests < 5 {
			t.Fatalf("%s sent %d requests", base.name(), requests)
		}
		for at := 1; at <= requests; at++ {
			for _, interrupt := range []string{"lost before", "lost after", "killed before", "killed after"} {
				for _, change := range []string{"nothing", "row written", "settled, row written", "peer replaced"} {
					for _, saved := range []bool{false, true} {
						c := base
						c.at, c.interrupt, c.change, c.savedPlan = at, interrupt, change, saved
						runResizeCase(t, c)
					}
				}
			}
		}
	}
}

// Another group takes the ID, or another caller resizes the pool, just before
// each read of an apply.
func TestInstanceGroupResizeAgainstOthers(t *testing.T) {
	t.Parallel()
	for name, other := range map[string]func(*resizePlatform){
		"another group takes the ID": func(f *resizePlatform) { f.uid = "00000000-0000-4000-8000-0000000000ff" },
		"another caller releases a host": func(f *resizePlatform) {
			i := slices.IndexFunc(f.hosts, func(host resizeHost) bool { return host.pool == "hosts" && host.state == "running" })
			f.settle()
			if f.held("hosts") > 2 {
				f.remove(f.hosts[i].id)
				f.desired["hosts"] = f.held("hosts")
			}
		},
		"another caller grows the pool": func(f *resizePlatform) {
			f.settle()
			if f.held("hosts") < 3 {
				f.add("hosts", 3-f.held("hosts"), "running")
				f.desired["hosts"] = 3
			}
			f.record()
		},
	} {
		for _, base := range []resizeCase{
			{start: 1, goal: 3}, {start: 4, goal: 2, release: []int{1, 3}},
			{start: 1, goal: 3, renamed: true}, {start: 4, goal: 2, release: []int{1, 3}, renamed: true},
		} {
			for at := 1; at <= 14; at++ {
				t.Run(strings.ReplaceAll(fmt.Sprintf("%s/%d to %d renamed %t/request %d", name, base.start, base.goal, base.renamed, at), " ", "-"), func(t *testing.T) {
					t.Parallel()
					r, plan := base.begin(t)
					f := r.platform
					f.requests = 0
					f.before = func(req *http.Request) {
						if f.requests == at && req.Method == http.MethodGet {
							other(f)
						}
					}
					result := r.config.apply(t.Context(), r.current.state, plan)
					if len(diagnosticErrors(result.diags)) == 0 && (base.goal < f.fewest || base.goal > f.most) {
						t.Errorf("the apply succeeded, and the pool never held %d hosts", base.goal)
					}
					if f.most > max(base.start, base.goal) || f.fewest < min(base.start, base.goal) {
						t.Errorf("the pool held from %d to %d hosts on the way from %d to %d", f.fewest, f.most, base.start, base.goal)
					}
				})
			}
		}
	}
}

// Private state from an earlier build or from v0.1.0 changes nothing.
func TestInstanceGroupResizeIgnoresOldReceipts(t *testing.T) {
	t.Parallel()
	for _, c := range []resizeCase{{start: 1, goal: 3}, {start: 4, goal: 2, release: []int{1, 3}}} {
		t.Run(fmt.Sprintf("%d to %d", c.start, c.goal), func(t *testing.T) {
			t.Parallel()
			r, _ := c.begin(t)
			keys := map[string][]byte{}
			if err := json.Unmarshal(r.current.private, &keys); err != nil {
				t.Fatal(err)
			}
			keys["instance_group_growth"] = []byte(`{"Stage":"requested","Before":{"UID":"gone"},"Targets":{"hosts":9}}`)
			keys["instance_group_release"] = []byte(`{"Stage":"release-requested","Snapshot":{"UID":"gone"},"Wanted":{"hosts":0}}`)
			private, err := json.Marshal(keys)
			if err != nil {
				t.Fatal(err)
			}
			r.current.private = private
			r.converge()
			if len(r.platform.admitted) != 1 {
				t.Errorf("admitted scales %v, want one", r.platform.admitted)
			}
		})
	}
}

// A host that stays after its release failed is never reported as released,
// and a plan without its name never replaces the group.
func TestInstanceGroupFailedReleaseStaysPlanned(t *testing.T) {
	t.Parallel()
	c := resizeCase{start: 3, goal: 2, release: []int{1}, outcome: "failed"}
	r, plan := c.begin(t)
	result := r.config.apply(t.Context(), r.current.state, plan)
	if text := protoDiagText(result.diags); !strings.Contains(text, "INTERNAL") || !strings.Contains(text, r.platform.hosts[1].id) {
		t.Fatalf("the failed release must name the platform's reason and the host: %s", text)
	}
	unnamed := groupProtocol(t, r.platform, time.Minute)(groupConfig{sizes: map[string]int{"hosts": 2}})
	state, private := unnamed.read(result.state, result.private)
	if plan = unnamed.plan(state, private); len(plan.replace) != 0 || !plan.state.Equal(state) {
		t.Fatalf("a plan that names no host changes the group: replaces %v\nprior: %s\nplan: %s", plan.replace, state, plan.state)
	}
	r.current = result
	r.converge()
}

// The counts of a running release drop before its hosts leave the list. A plan
// made then neither fails nor replaces the group, and its apply sends nothing.
func TestInstanceGroupPlanDuringARelease(t *testing.T) {
	t.Parallel()
	for _, leaving := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("%d hosts gone from the counts", leaving), func(t *testing.T) {
			t.Parallel()
			c := resizeCase{start: 4, goal: 2, release: []int{1, 3}, at: 5, interrupt: "killed after"}
			r, plan := c.begin(t)
			f := r.platform
			for f.at = 1; len(f.admitted) == 0; c.at++ {
				r.interrupted(c, plan)
			}
			f.reads, f.leaving = -2, leaving // the release still runs for a refresh and a plan
			state, private := r.config.read(r.current.state, r.current.private)
			during := r.config.plan(state, private)
			if len(during.replace) != 0 || during.state.Equal(state) {
				t.Fatalf("a plan during the release: replaces %v, warns %v", during.replace, during.warnings)
			}
			f.leaving = 0
			r.current = r.config.apply(t.Context(), state, during)
			if errs := diagnosticErrors(r.current.diags); len(errs) != 0 || len(f.admitted) != 1 {
				t.Fatalf("the apply after it: %v, admitted %v", errs, f.admitted)
			}
			r.converge()
		})
	}
}

// TestInstanceGroupResizeAfterARefusedSend simulates another caller growing
// the pool just before the request arrives. Apply succeeds if the pool reached
// its target. Otherwise it fails and the next apply resumes
// from the current size.
func TestInstanceGroupResizeAfterARefusedSend(t *testing.T) {
	t.Parallel()
	for _, held := range []int{2, 3} {
		t.Run(fmt.Sprintf("%d held", held), func(t *testing.T) {
			t.Parallel()
			r, plan := resizeCase{start: 1, goal: 3}.begin(t)
			f := r.platform
			f.before = func(req *http.Request) {
				if req.Method == http.MethodPost {
					f.before = nil
					f.add("hosts", held-1, "running")
					f.desired["hosts"] = 3
					f.record()
				}
			}
			r.current = r.config.apply(t.Context(), r.current.state, plan)
			if errs := diagnosticErrors(r.current.diags); (len(errs) == 0) != (held == 3) || len(f.admitted) != 0 {
				t.Fatalf("with %d hosts held: errors %v, admitted %v", held, errs, f.admitted)
			}
			r.converge()
			if f.most != 3 {
				t.Errorf("the pool held up to %d hosts, want 3", f.most)
			}
		})
	}
}

// The platform reports no counts for a pool created at zero, or for one whose
// reservation it can't find. Neither blocks a change to another pool.
func TestInstanceGroupResizeBesideAnUncountedPool(t *testing.T) {
	t.Parallel()
	for other := range 2 {
		for _, c := range []resizeCase{{start: 1, goal: 3}, {start: 4, goal: 2, release: []int{1, 3}}} {
			t.Run(fmt.Sprintf("%d to %d beside %d", c.start, c.goal, other), func(t *testing.T) {
				t.Parallel()
				f := newResizePlatform(t, c.start)
				f.uncounted, f.desired["other"] = "other", other
				if other == 0 {
					f.hosts = f.hosts[:c.start]
				}
				var names []string
				for _, i := range c.release {
					f.hosts[i].state = "not_provisioned"
					names = append(names, f.hosts[i].id)
				}
				run := groupProtocol(t, f, time.Minute)
				initial := run(groupConfig{sizes: map[string]int{"hosts": c.start, "other": other}})
				state, private := initial.read(initial.config, nil)
				resize := run(groupConfig{sizes: map[string]int{"hosts": c.goal, "other": other}, release: names})
				got := resize.apply(t.Context(), state, resize.plan(state, private))
				if errs := diagnosticErrors(got.diags); len(errs) != 0 || f.held("hosts") != c.goal {
					t.Fatalf("the pool holds %d of %d hosts, errors %v", f.held("hosts"), c.goal, errs)
				}
			})
		}
	}
}

// Growing a pool created at zero gets the platform's reason at once, though
// the platform reports no counts for it.
func TestInstanceGroupResizeOfAPoolCreatedEmpty(t *testing.T) {
	t.Parallel()
	f := newResizePlatform(t, 1)
	f.uncounted, f.desired["other"], f.hosts = "other", 0, f.hosts[:1]
	run := groupProtocol(t, f, time.Minute)
	initial := run(groupConfig{sizes: map[string]int{"hosts": 1, "other": 0}})
	state, private := initial.read(initial.config, nil)
	grow := run(groupConfig{sizes: map[string]int{"hosts": 1, "other": 2}})
	if text := protoDiagText(grow.apply(t.Context(), state, grow.plan(state, private)).diags); !strings.Contains(text, "POOL_EMPTY") {
		t.Fatalf("the platform's reason is missing: %s", text)
	}
}

// TestInstanceGroupNamedReleaseOfAGoneGroupIsRefused skips refresh so the plan
// can request a release from a missing group. Planning must stop and explain
// how to recover.
func TestInstanceGroupNamedReleaseOfAGoneGroupIsRefused(t *testing.T) {
	t.Parallel()
	r, _ := resizeCase{start: 4, goal: 2, release: []int{1, 3}}.begin(t)
	r.platform.gone = true
	_, errs := r.config.tryPlan(r.current.state, r.current.private)
	if len(errs) != 1 {
		t.Fatalf("errors %v, want one", errs)
	}
	containsAll(t, "the refusal", errs[0], `The instance group "pig" is gone`, "without `-refresh=false`", "plans a new instance group")
	if len(r.platform.admitted) != 0 {
		t.Errorf("the plan sent %v", r.platform.admitted)
	}
}

// TestInstanceGroupNamedReleaseFromAnotherGroupIsRefused checks that the
// provider verifies the group's UID before listing hosts. A different group
// with the same ID must keep its hosts.
func TestInstanceGroupNamedReleaseFromAnotherGroupIsRefused(t *testing.T) {
	t.Parallel()
	r, _ := resizeCase{start: 4, goal: 2, release: []int{1, 3}}.begin(t)
	r.platform.uid = "00000000-0000-4000-8000-0000000000ff"
	_, errs := r.config.tryPlan(r.current.state, r.current.private)
	if len(errs) != 1 {
		t.Fatalf("errors %v, want one", errs)
	}
	containsAll(t, "the refusal", errs[0], "Could not read the instance group to plan a named release", "under its ID and UID")
	if len(r.platform.admitted) != 0 {
		t.Errorf("the plan sent %v", r.platform.admitted)
	}
}

// These errors stop `terraform destroy` too, so they say how to get past that.
func TestARefusedReleaseSaysHowToDestroy(t *testing.T) {
	const id = "inst-0123456789abcdef0123456789abcdef"
	unknown := tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, tftypes.UnknownValue)
	named := func(ids ...string) tftypes.Value {
		var values []tftypes.Value
		for _, one := range ids {
			values = append(values, str(one))
		}
		return tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, values)
	}
	for name, release := range map[string]map[string]tftypes.Value{
		"not an instance ID": {"hosts": named("not-an-instance-id")},
		"under two pools":    {"hosts": named(id), "others": named(id)},
		"not known yet":      {"hosts": unknown},
	} {
		t.Run(name, func(t *testing.T) {
			platform := newResizePlatform(t, 2)
			run := groupProtocol(t, platform, time.Minute)
			initial := run(groupConfig{sizes: map[string]int{"hosts": 2}})
			state, private := initial.read(initial.config, nil)
			changed := run(groupConfig{sizes: map[string]int{"hosts": 2}})
			changed.config = withValues(t, changed.config, map[string]tftypes.Value{nameGroupReleaseInstances: tftypes.NewValue(
				tftypes.Map{ElementType: tftypes.Set{ElementType: tftypes.String}}, release)})
			_, errs := changed.tryPlan(state, private)
			if said := strings.Join(errs, "\n"); len(errs) == 0 || !strings.Contains(said, "terraform destroy -refresh=false") {
				t.Errorf("the plan's error doesn't say how to destroy: %q", said)
			}
		})
	}
}
