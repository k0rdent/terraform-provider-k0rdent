package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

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
	if !realAPI {
		t.Parallel()
	}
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
	if !realAPI {
		t.Parallel()
	}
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
// with its name and a token of its own.
func (p *pipelineRun) reuseName(original string) (replacement, token string) {
	p.t.Helper()
	p.delete(original)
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
	mustSay(p.t, "plan over another cluster", planned, "applying refuses to adopt it")
	p.requireActions("create over another cluster", p.readSavedPlan("over-another"), "create")
	out := p.expect(1, "apply", "-input=false", "over-another.tfplan")
	mustSay(p.t, "create over another cluster", out, "already exists", why, "it is not taken over")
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
