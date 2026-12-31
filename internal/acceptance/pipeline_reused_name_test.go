package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/poolcapacity"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

func TestAccPipeline_LeaveAReusedNameAlone(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "reused-name")
	defer p.verifyBackend()
	original := p.create()
	replacement, _ := p.reuseName(original)
	p.refuseReusedName(original, replacement)
	p.requireCreates(2)
}

func TestAccPipeline_SavedDestroyLeavesAReusedName(t *testing.T) { //nolint:paralleltest // Both fixtures need an exclusive turn holding capacity on a real API.
	parallelWithoutServers(t)
	p := newPipelineRun(t, "saved-destroy-reuse")
	defer p.verifyBackend()
	original := p.seed(p.token)
	p.saveDestroyOfAdopted(original)
	replacement, token := p.reuseName(original)
	p.applyDestroyOverReuse("saved-destroy", original, replacement, token)
	p.requireCreates(2)
	p.delete(replacement)
}

// TestAccPipeline_ReusedName runs both cases with one original cluster and one
// replacement. The first state created the original. A second state adopted it
// and saved a destroy plan.
func TestAccPipeline_ReusedName(t *testing.T) { //nolint:paralleltest // Its clusters need an exclusive turn holding capacity on a real API.
	parallelWithoutServers(t)
	p := newPipelineRun(t, "reused")
	defer p.verifyBackend()
	emptyTags := fmt.Sprintf("resource %q %q { tags = {} }\n", clusterType, "test")
	writeFile(t, filepath.Join(p.dir, "tags_override.tf"), emptyTags)
	original := p.create()
	if p.observe().Tags[createTokenKey] != p.token {
		t.Fatal("create with empty tags lost the token")
	}

	// The original state's own destroy, with the inputs the create had.
	config, vars := p.failedInputs()
	p.planDestroy(ordinaryDestroy, original)

	// Adoption must omit tags. The platform reports no user tags for {}.
	second := p.withEmptyState()
	defer second.verifyBackend()
	r := reusedName{owner: p, second: second, original: original, config: config, vars: vars}
	for _, check := range r.checks() {
		passed := check.state.subtest(t, check.name, check.run)
		if check.name == testmatrix.ReusedSaveDestroy {
			r.saved = passed
			r.replacement, r.token = p.reuseName(original)
		}
	}
	p.requireCreates(2)
	p.delete(r.replacement)
}

type reusedName struct {
	owner, second                *pipelineRun
	original, replacement, token string
	saved                        bool
	config                       string // the original state's inputs at the create
	vars                         map[string]string
}

const ordinaryDestroy = "ordinary-destroy"

type reusedNameCheck struct {
	name  string
	state *pipelineRun
	run   func()
}

func (r *reusedName) checks() []reusedNameCheck {
	return []reusedNameCheck{
		{testmatrix.ReusedSaveDestroy, r.second, func() {
			r.second.init()
			r.second.saveDestroyOfAdopted(r.original)
		}},
		{testmatrix.ReusedLeaveAlone, r.owner, func() {
			r.owner.requireFailedInputs(r.config, r.vars)
			held := r.owner.savedBackendState()
			r.owner.applyDestroyOverReuse(ordinaryDestroy, r.original, r.replacement, r.token)
			// The next steps run against the replacement while state still records the
			// original cluster.
			r.owner.backend.restore("/"+r.owner.name, held)
			r.owner.refuseReusedName(r.original, r.replacement)
		}},
		{testmatrix.ReusedApplyDestroy, r.second, func() {
			if !r.saved {
				r.second.t.Fatal("there's no saved destroy to apply")
			}
			r.second.applyDestroyOverReuse("saved-destroy", r.original, r.replacement, r.token)
		}},
	}
}

func TestReusedNameRunsEveryNamedCheck(t *testing.T) {
	t.Parallel()
	var r reusedName
	var got []string
	for _, check := range r.checks() {
		got = append(got, testmatrix.PipelineReusedNameTest+"/"+check.name)
	}
	if want := testmatrix.ReusedNameChecks(); !slices.Equal(got, want) {
		t.Fatalf("the reused name test runs %v, and a release requires %v", got, want)
	}
}

// subtest runs part of a test that reports on its own.
func (p *pipelineRun) subtest(t *testing.T, name string, run func()) bool {
	t.Helper()
	defer func() { p.t = t }()
	return t.Run(name, func(t *testing.T) {
		p.t = t
		run()
	})
}

// reuseName deletes the original outside Terraform and creates another cluster
// with its name and a token of its own. The platform accepts a create that it has
// too few servers for and fails the cluster later, so this waits for enough.
func (p *pipelineRun) reuseName(original string) (replacement, token string) {
	p.t.Helper()
	deleted := p.delete(original)
	var nodes int64
	for _, pool := range deleted.NodePools {
		nodes += int64(pool.NodeCount)
	}
	awaitCreateRoom(p.t, max(1, nodes))
	token = pipelineRandomHex(p.t, 32)
	replacement = p.seed(token)
	if replacement == original {
		p.t.Fatalf("the replacement reused the original UID %s", original)
	}
	return replacement, token
}

// refuseReusedName runs a teardown in the state that created the original. It
// records nothing and leaves the replacement alone.
func (p *pipelineRun) refuseReusedName(original, replacement string) {
	p.t.Helper()
	rows := p.state()
	if len(rows) != 1 || rows[0].attributes.UID != original {
		p.t.Fatalf("the state holds %+v before the teardown, want only original UID %s", rows, original)
	}
	p.refuseRerunOverAnother(replacement)
	start := p.recorder.mark()
	p.recordsNothing("adopt", "Nothing shows that cluster", "its create token does not exactly match", original, replacement)
	if got := p.observe().UID; got != replacement {
		p.t.Fatalf("the teardown changed the replacement UID from %s to %s", replacement, got)
	}
	p.requireNoWrites(start, "reused-name refusal")

	// Without adopt_only the same configuration is refused, whether the
	// replacement carries another token or none.
	p.requireNoManagedState()
	p.refuseCreateOverAnother(replacement, "its create token does not exactly match")
	s := sharedCluster{pipelineRun: p, uid: replacement}
	tags := p.observe().Tags
	// A later check needs the replacement's token, also when this one fails.
	defer s.setTags(tags)
	s.setTags(map[string]string{})
	p.refuseCreateOverAnother(replacement, "it carries no create token, so it cannot exactly match")
}

// refuseRerunOverAnother reruns the configuration without adopt_only on a copy
// of state. The rerun drops the original row, which teardown also needs to
// test.
func (p *pipelineRun) refuseRerunOverAnother(replacement string) {
	p.t.Helper()
	rerun := p.withCopiedState()
	defer rerun.verifyBackend()
	rerun.refuseCreateOverAnother(replacement, "its create token does not exactly match")
}

// refuseCreateOverAnother runs an ordinary plan and apply, without adopt_only,
// while a cluster that isn't this configuration's has the name. The plan warns,
// and the apply has to fail without sending anything or keeping a row.
func (p *pipelineRun) refuseCreateOverAnother(uid, why string) {
	p.t.Helper()
	p.addEnv("TF_VAR_adopt_only", "false")
	before := p.observe()
	start := p.recorder.mark()
	// The plan helper rejects the advice for somebody else's cluster.
	planned := p.expect(0, "plan", "-input=false", "-out=over-another.tfplan")
	mustSay(p.t, "plan over another cluster", planned, "the apply doesn't take it over")
	p.requireActions("create over another cluster", p.readSavedPlan("over-another"), "create")
	out := p.expect(1, "apply", "-input=false", "over-another.tfplan")
	mustSay(p.t, "create over another cluster", out, "already exists", why, "Nothing shows that this configuration created")
	p.requireNoManagedState()
	p.requireNoWrites(start, "create over another cluster")
	if after := p.observe(); after.UID != uid || after.State != before.State || !maps.Equal(after.Tags, before.Tags) {
		p.t.Fatalf("the refused create left UID %s in state %s, want %s in %s with its tags", after.UID, after.State, uid, before.State)
	}
}

// saveDestroyOfAdopted adopts the original into an empty state and saves a
// destroy plan for it.
func (p *pipelineRun) saveDestroyOfAdopted(original string) {
	p.t.Helper()
	p.requireNoManagedState()
	start := p.recorder.mark()
	p.planAdoption("adopt-original", original)
	p.apply("adopt-original")
	p.requireNoWrites(start, "adoption of the original cluster")
	p.checkState(original, "active")
	p.planDestroy("saved-destroy", original)
}

// applyDestroyOverReuse applies the saved destroy after another cluster takes
// the name. State must drop the original row without changing the replacement.
// The recorder blocks all writes to protect the replacement. Any write attempt
// fails the test.
func (p *pipelineRun) applyDestroyOverReuse(label, original, replacement, token string) {
	p.t.Helper()
	direct := p.recorder
	p.recorder = newPipelineRecorder(p.t, endpoint)
	p.recorder.refuseWrites()
	p.addEnv(provider.EnvVar("ENDPOINT"), p.recorder.endpoint)
	defer func() {
		for _, row := range p.recorder.snapshot() {
			p.t.Logf("API, writes refused: %s", row)
		}
		p.recorder = direct
		p.addEnv(provider.EnvVar("ENDPOINT"), direct.endpoint)
	}()
	start := p.recorder.mark()
	out := p.applyOld(label)
	requireNoReplayWrites(p.t, p.recorder, "the saved destroy over a reused name")
	if err := p.recorder.traceSince(p.path, start).provesGone(p.path, original); err != nil {
		p.t.Fatalf("the saved destroy let go of the original without seeing it gone: %v", err)
	}
	p.requireNoManagedState()
	p.requireNoWrites(start, "saved destroy over a reused name")
	mustSay(p.t, "saved destroy", out, "is another cluster now", original, replacement, "sent nothing to it")
	row := p.observe()
	if row.UID != replacement || row.State != "active" || row.Tags[createTokenKey] != token {
		p.t.Fatalf("saved destroy changed the replacement: UID %s, state %s, want UID %s and active with its create token",
			row.UID, row.State, replacement)
	}
}

// The platform accepts a create that it has no server for and fails the cluster
// later, so the replacement has to wait until enough servers are free.
//
//nolint:paralleltest // It sets the landscape and the environment that the wait reads.
func TestReuseNameWaitsForAFreeServer(t *testing.T) {
	for _, tc := range []struct {
		name, source string
		nodes        int
	}{
		{"one server in the reservation", poolcapacity.OrgMachines, 1},
		{"two servers in the reservation", poolcapacity.OrgMachines, 2},
		{"one server with quota room", "", 1},
		{"two servers with quota room", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkReuseNameServerRoom(t, tc.source, tc.nodes)
		})
	}
}

func checkReuseNameServerRoom(t *testing.T, source string, nodes int) {
	t.Helper()
	const secondServerReading = 3
	server, readingsAtCreate := reuseNameServer(t, nodes, secondServerReading)
	p := newPipelineDeletionFixture(t, server)
	p.path = clusterCollection + "/" + p.name
	p.owned = map[string]bool{"original": true}

	was := quotaRoomWaits
	t.Cleanup(func() { quotaRoomWaits = was })
	quotaRoomWaits = quotaWaits{room: 3 * time.Second, outage: 3 * time.Second, pause: 10 * time.Millisecond}
	setCleanupLandscape(t, true, server.URL, "fixture")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte("#!/bin/sh\nexec curl -fsS '"+server.URL+"/machines'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"PATH":                     dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		poolcapacity.SourceSetting: source, "K0RDENT_REGION": accRegion, quotaOrganization: "org-a",
		"REAL_API_NODE_BUDGET": "3", "REAL_API_CAPACITY_POOLS": "nico/gpu=3",
		"REAL_API_PROMETHEUS_URL": server.URL + "/api/v1/query", "REAL_API_PROMETHEUS_TOKEN": "",
		realConfirm: "fixture", "ACC_REAL_PIPELINE_NODE_POOL": fmt.Sprintf(`{"gpu-workers":{"node_count":%d}}`, nodes-1),
		provider.EnvVar("CLIENT_ID"): "fixture-client", provider.EnvVar("CLIENT_SECRET"): "fixture-quota-secret",
	} {
		t.Setenv(key, value)
	}
	replacement, _ := p.reuseName("original")
	wantReads := 1
	if nodes == 2 {
		wantReads = secondServerReading
	}
	if readings := readingsAtCreate(); replacement != "replacement" || readings != wantReads {
		t.Errorf("the name went to %q after %d server readings, want the replacement after %d readings for %d nodes", replacement, readings, wantReads, nodes)
	}
}

func reuseNameServer(t *testing.T, nodes, secondServerReading int) (*httptest.Server, func() int) {
	t.Helper()
	var mu sync.Mutex
	held, readings, atCreate := "original", 0, 0
	readFree := func() int {
		readings++
		if readings < secondServerReading {
			return 1
		}
		return 2
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/machines":
			writeReuseNameMachines(w, readFree())
			return
		case r.URL.Path == "/api/v1/query":
			writeReuseNameCapacity(w, r, readFree)
			return
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			_, _ = fmt.Fprint(w, `{"access_token":"fixture-quota-token","token_type":"Bearer","expires_in":900}`)
			return
		case strings.HasSuffix(r.URL.Path, "/quota"):
			_, _ = fmt.Fprintf(w, `{"dimensions":[{"dimension":"node_count","enforced":true,"headroom":2,"bindingScope":"project",
				"scopes":[{"scope":"tenant","targetId":"org-a"},{"scope":"project","targetId":%q,"limit":3,"used":1,"headroom":2}]}]}`, accProject)
			return
		case r.URL.Path == clusterTypeRef:
			_, _ = fmt.Fprint(w, `{"nodePools":[{"id":"control-plane","machineType":"/compute/machine-types/gpu","nodeCountDefault":1},
				{"id":"gpu-workers","machineType":"/compute/machine-types/gpu","nodeCountDefault":0}]}`)
			return
		case r.Method == http.MethodDelete:
			held = ""
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost:
			atCreate = readings
			var request pipelineCluster
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil || request.nodesIn("gpu-workers") != nodes-1 {
				t.Errorf("replacement requested pools %v, %v, want %d workers", request.NodePools, err, nodes-1)
			}
			held = "replacement"
			w.WriteHeader(http.StatusCreated)
		case held == "":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, pipelineNotFound)
			return
		}
		if _, err := fmt.Fprintf(w, `{"uid":%q,"state":"active","nodePools":[{"id":"control-plane","nodeCount":1},{"id":"gpu-workers","nodeCount":%d}]}`, held, nodes-1); err != nil {
			t.Error(err)
		}
	}))
	return server, func() int {
		mu.Lock()
		defer mu.Unlock()
		return atCreate
	}
}

func writeReuseNameMachines(w http.ResponseWriter, free int) {
	items := make([]string, 0, 3)
	for i := range 3 {
		state := `"phase":"Ready"`
		if i >= free {
			state = `"phase":"Ready","instanceTypeId":"old-type"`
		}
		items = append(items, fmt.Sprintf(`{"metadata":{"name":"machine-%d"},"spec":{"labels":{"k0rdent.io/org_pool":"org-a"},%s}}`, i, state))
	}
	_, _ = fmt.Fprintf(w, `{"kind":"MachineList","apiVersion":"nico.mirantis.com/v1alpha1","metadata":{"resourceVersion":"10"},"items":[%s]}`, strings.Join(items, ","))
}

func writeReuseNameCapacity(w http.ResponseWriter, r *http.Request, readFree func() int) {
	query := r.URL.Query()
	now := query.Get("time")
	value := now
	if !strings.HasPrefix(query.Get("query"), "timestamp(") {
		value = fmt.Sprint(readFree())
	}
	_, _ = fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"kind":"free","provider":"nico","region":%q,"machine_type":"gpu"},"value":[%s,%q]}]}}`, accRegion, now, value)
}

// A server came back about 25 minutes after its cluster's delete both times it
// was measured. A check that gives up near that calls a slow wipe a lost server.
func TestTheEarlyDeleteCheckOutlastsAWipe(t *testing.T) {
	t.Parallel()
	const measured = 25 * time.Minute
	if s := poolServers(); s.settle+s.limit < 2*measured {
		t.Errorf("the check gives up after %s, and a server took %s to come back", s.settle+s.limit, measured)
	}
}

// The platform can hold a deleted cluster's quota for a while after its 404, and
// the replacement's create has to wait for that.
func TestReuseNameWaitsForTheOriginalsQuota(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	held, refused := "original", 0
	var gone time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodDelete:
			held, gone = "", time.Now()
			w.WriteHeader(http.StatusNoContent)
			return
		case r.Method == http.MethodPost && time.Since(gone) < 2*time.Second:
			refused++
			writeSeedRefusal(t, w, "QUOTA_EXCEEDED")
			return
		case r.Method == http.MethodPost:
			held = "replacement"
			w.WriteHeader(http.StatusCreated)
		case held == "":
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprint(w, pipelineNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(pipelineCluster{UID: held, State: "active"}); err != nil {
			t.Error(err)
		}
	}))
	p := newPipelineDeletionFixture(t, server)
	p.path = clusterCollection + "/" + p.name
	p.owned = map[string]bool{"original": true}
	replacement, _ := p.reuseName("original")
	if replacement != "replacement" || refused == 0 {
		t.Errorf("the name went to %q after %d refused creates, want the replacement after at least one", replacement, refused)
	}
	p.requireCreates(1)
}
