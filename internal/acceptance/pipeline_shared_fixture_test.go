package acceptance

import (
	"errors"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// sharedCluster is one cluster that several checks use in turn. The embedded
// run created it, and that run's cleanup deletes it if a check doesn't.
type sharedCluster struct {
	*pipelineRun
	held     *pipelineRun      // its state holds the cluster, nil after a check with state failed
	uid, old string            // old is the token the next check must preserve
	tags     map[string]string // what the cluster carries whenever a check starts
	display  string            // the name a passed check left the cluster with
	earlier  string            // version kept for destroy after a refused update
	refused  int               // creates sent for the taken ID
	failed   bool
}

func runSharedCluster(t *testing.T, checks []sharedCheck) {
	t.Helper()
	p := newPipelineRun(t, "shared")
	defer p.verifyBackend()
	p.addEnv("TF_VAR_cluster_type", p.recorder.endpoint+clusterTypeRef)
	s := &sharedCluster{pipelineRun: p, held: p, old: p.token, display: p.name, uid: p.create()}
	s.tags = p.observe().Tags
	for _, check := range checks {
		s.check(t, check)
	}
}

// check runs one check as a subtest. After a check with state fails, the next
// one adopts the cluster into an empty state first, so it doesn't depend on
// what the failed one left. It returns whether this one passed.
func (s *sharedCluster) check(t *testing.T, c sharedCheck) bool {
	t.Helper()
	lost := c.state && s.held == nil
	if lost {
		s.held = s.emptyState()
		s.held.keyed = true
		s.held.writeModule()
	}
	finished := false
	passed := t.Run(c.name, func(t *testing.T) {
		s.reportTo(t)
		s.ready()
		if lost {
			s.adoptAgain()
		}
		c.run(s)
		finished = !t.Failed()
	})
	s.reportTo(t)
	s.failed = s.failed || !passed
	if c.state && !finished {
		s.held = nil
	}
	return passed
}

func (s *sharedCluster) reportTo(t *testing.T) {
	s.t = t
	if s.held != nil {
		s.held.t = t
	}
}

// ready puts back the tags a failed check may have changed.
func (s *sharedCluster) ready() {
	s.t.Helper()
	row := s.observe()
	if row.UID != s.uid {
		s.t.Fatalf("the shared cluster has UID %s, want %s", row.UID, s.uid)
	}
	if maps.Equal(row.Tags, s.tags) {
		return
	}
	if !s.failed {
		s.t.Error("the cluster's tags changed, and no check so far failed")
	}
	s.setTags(s.tags)
}

// setTags replaces every tag on the cluster outside Terraform, and waits until
// the platform reports them on an active cluster.
func (s *sharedCluster) setTags(tags map[string]string) {
	s.t.Helper()
	s.replaceTags(s.uid, tags, s.deletePollInterval())
}

// replaceTags sets the tags of the cluster with uid. The platform can take as long
// as any operation to report them.
func (p *pipelineRun) replaceTags(uid string, tags map[string]string, pause time.Duration) {
	p.t.Helper()
	ctx, cancel := p.readContext()
	defer cancel()
	another := func(row *pipelineCluster) bool { return row == nil || uid != "" && row.UID != uid }
	if row := p.read(ctx); another(row) {
		p.t.Fatalf("refused to set tags: %s is %+v, want UID %q", p.path, row, uid)
	}
	p.api(ctx, http.MethodPatch, p.path, map[string]any{"tags": tags}, http.StatusOK, http.StatusAccepted)
	for {
		row := p.read(ctx)
		switch {
		case another(row):
			p.t.Fatalf("%s is %+v after its tags were set, want UID %q", p.path, row, uid)
		case row.State == "active" && maps.Equal(row.Tags, tags):
			return
		}
		if err := waitCleanupPoll(ctx, pause); err != nil {
			p.t.Fatalf("the platform didn't report the tags this test set: %v", err)
		}
	}
}

// emptyState is a run in a new directory with an empty state, which carries
// the cluster's current token and only adopts.
func (s *sharedCluster) emptyState() *pipelineRun {
	s.t.Helper()
	fresh := s.newDirectory()
	fresh.keyed = false
	fresh.writeModule()
	fresh.backend = newPipelineStateBackend(s.t)
	fresh.backend.attach(fresh.cliRun, "/"+fresh.name)
	fresh.useToken(s.tags[createTokenKey])
	fresh.addEnv("TF_VAR_display_name", s.display)
	fresh.addEnv("TF_VAR_cluster_type", clusterTypeRef)
	fresh.addEnv("TF_VAR_adopt_only", "true")
	return fresh
}

// adoptAgain brings the cluster into the new state and turns adopt_only off
// again, which is how a create leaves it.
func (s *sharedCluster) adoptAgain() {
	s.t.Helper()
	p := s.held
	p.init()
	p.requireNoManagedState()
	p.planAdoption("adopt-again", s.uid)
	p.apply("adopt-again")
	s.adoptOnlyOff()
}

// adoptOnlyOff disables adopt_only and checks that the next plan is empty, as
// after a create.
func (s *sharedCluster) adoptOnlyOff() {
	s.t.Helper()
	p := s.held
	p.addEnv("TF_VAR_adopt_only", "false")
	p.plan("adopt-only-off", 0)
	p.apply("adopt-only-off")
	p.checkState(s.uid, "active")
}

// useToken changes the configured create token and updates the checks that
// detect that token in a plan or state.
func (p *pipelineRun) useToken(token string) {
	p.t.Helper()
	p.token = token
	p.addEnv("TF_VAR_create_token", token)
	p.addEnv(testmatrix.RejectPlannedPrivateTokenEnv, token)
}

func (s *sharedCluster) requireUnchanged(step string) {
	s.t.Helper()
	row := s.observe()
	if row.UID != s.uid || row.Tags[createTokenKey] != s.tags[createTokenKey] || !maps.Equal(row.Tags, s.tags) {
		s.t.Fatalf("%s left UID %s, want %s, with its token kept = %t and its tags kept = %t", step, row.UID, s.uid,
			row.Tags[createTokenKey] == s.tags[createTokenKey], maps.Equal(row.Tags, s.tags))
	}
}

func (p *pipelineRun) requireOnlyClusterReads(start int) {
	p.t.Helper()
	for _, req := range p.recorder.snapshot()[start:] {
		if req.method != http.MethodGet && strings.Contains(req.path, "/compute/clusters") {
			p.t.Fatalf("sent a cluster write: %v", req)
		}
	}
}

func runSharedFailure(t *testing.T, check string) string {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAccSharedCluster_AFailedCheckHidesNoOther$", "-test.v")
	cmd.Env = append(quietEnviron(), sharedFailure+"="+check)
	out, err := cmd.CombinedOutput()
	var exited *exec.ExitError
	if !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("the shared cluster test exited with %v, want 1\n%s", err, out)
	}
	return string(out)
}
