package acceptance

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/testmatrix"
)

// TestAccPipeline_SharedCluster shares one cluster across checks that expect a
// refusal or leave servers unchanged. On hardware, it runs the assertions from
// the separate cases in testmatrix.MergedCases. Checks continue after a
// failure.
func TestAccPipeline_SharedCluster(t *testing.T) { //nolint:paralleltest // hardware cases share capacity
	if onLocalKind() {
		t.Parallel()
	}
	runSharedCluster(t, sharedChecks())
}

// sharedCheck is one check on the shared cluster. A check with state works on
// the state that holds the cluster at its keyed address.
type sharedCheck struct {
	name  string
	state bool
	run   func(*sharedCluster)
}

// sharedChecks are the checks in testmatrix.SharedClusterChecks, in that order.
func sharedChecks() []sharedCheck {
	return []sharedCheck{
		// It runs before the cluster has its keyed address, and the move works
		// from the state it leaves either way.
		{testmatrix.SharedAbsoluteType, false, (*sharedCluster).absoluteClusterType},
		{testmatrix.SharedMove, true, (*sharedCluster).move},
		{testmatrix.SharedOlderCluster, true, (*sharedCluster).tokenOnAnOlderCluster},
		{testmatrix.SharedTags, true, (*sharedCluster).tagChanges},
		{testmatrix.SharedRename, true, (*sharedCluster).unansweredRename},
		{testmatrix.SharedRefusedVersion, true, (*sharedCluster).refusedVersion},
		{testmatrix.SharedTakenID, true, (*sharedCluster).takenID},
		// This check removes the created row. Only the recovered row can be destroyed.
		{testmatrix.SharedRecovery, true, (*sharedCluster).recoverWithNewToken},
		{testmatrix.SharedScopeID, false, (*sharedCluster).otherID},
		{testmatrix.SharedScopeProject, false, (*sharedCluster).otherProject},
		{testmatrix.SharedScopeRegion, false, (*sharedCluster).otherRegion},
		{testmatrix.SharedWrongToken, false, (*sharedCluster).wrongToken},
		{testmatrix.SharedMissingToken, false, (*sharedCluster).missingToken},
		{testmatrix.SharedDestroy, true, (*sharedCluster).adoptAndDestroy},
	}
}

func (s *sharedCluster) move() {
	p := s.held
	p.moveToKeyedModule()
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("move", 0)
	managed := pipelineManagedChanges(plan)
	if len(managed) != 1 || managed[0].Change.Importing != nil || managed[0].PreviousAddress != clusterType+".test" ||
		managed[0].Address != p.address() || !managed[0].Change.Actions.NoOp() && !managed[0].Change.Actions.Update() {
		p.t.Fatalf("the address move has the wrong managed change: %+v", managed)
	}
	if !strings.Contains(out, "(moved from "+clusterType+".test)") && !strings.Contains(out, "has moved to") {
		p.t.Fatalf("the plan doesn't show the address move:\n%s", out)
	}
	p.apply("move")
	p.requireNoWrites(start, "address move")
	p.checkState(s.uid, "active")
	p.planDestroy("destroy-after-the-move", s.uid)
	s.requireUnchanged("the address move")
	p.requireCreates(1)
}

func (s *sharedCluster) tokenOnAnOlderCluster() {
	p := s.held
	start := p.recorder.mark()
	s.adoptOnlyOff()
	p.requireNoWrites(start, "turning adoption off after the move")
	if s.observe().Tags[createTokenKey] != s.old {
		p.t.Fatal("the cluster doesn't carry the older token")
	}
	p.useToken(pipelineRandomHex(p.t, 32))
	out, plan := p.plan("retag", 0)
	p.requireActions("retag", plan, "update")
	p.requireTokenOnlyChange(plan)
	mustSay(p.t, "retag plan", out, "create token tag will be written")
	start = p.recorder.mark()
	p.apply("retag")
	writes := p.recorder.writesSince(start)
	if len(writes) != 1 || writes[0].method != http.MethodPatch || writes[0].path != p.path ||
		writes[0].status != http.StatusOK && writes[0].status != http.StatusAccepted {
		p.t.Fatalf("retag sent %+v, want one accepted PATCH", writes)
	}
	row := p.observe()
	if row.UID != s.uid || row.Tags[createTokenKey] != p.token {
		p.t.Fatalf("retag left UID %s and the configured token = %t, want UID %s and the token written",
			row.UID, row.Tags[createTokenKey] == p.token, s.uid)
	}
	_, settled := p.plan("retag-settled", 0)
	p.requireActions("retag settled", settled)
	s.old, s.tags = p.token, row.Tags
}

func (s *sharedCluster) recoverWithNewToken() {
	p := s.held
	p.expect(0, "state", "rm", p.address())
	p.requireNoManagedState()
	// The run that recovers the cluster names no tags.
	writeFile(p.t, filepath.Join(p.dir, "tags_override.tf"), "")
	p.writeModule()
	start := p.recorder.mark()
	p.planAdoption("recover", s.uid)
	p.apply("recover")
	p.requireNoWrites(start, "recovery adoption")
	p.checkState(s.uid, "active")
	p.planDestroy("destroy-after-the-recovery", s.uid)
	p.requireCreates(1 + s.refused)
	s.tags = p.observe().Tags
}

// The token is write-only. Only the live and owned token digests and the
// resulting tags can change. A second edit could mask a missing token update.
func (p *pipelineRun) requireTokenOnlyChange(plan *tfjson.Plan) {
	p.t.Helper()
	change := p.onlyChange(plan).Change
	before, hadBefore := change.Before.(map[string]any)
	after, hadAfter := change.After.(map[string]any)
	if !hadBefore || !hadAfter || before["adopt_only"] != false || after["adopt_only"] != false {
		p.t.Fatal("retag needs adopt_only off before and after the token change")
	}
	unknown, ok := change.AfterUnknown.(map[string]any)
	if !ok {
		p.t.Fatal("retag plan does not report which attributes it will recompute")
	}
	for _, key := range []string{"create_token_digest", "owned_create_token_digest"} {
		if digest, ok := before[key].(string); !ok || digest == "" || unknown[key] != true {
			p.t.Errorf("retag should recompute the recorded %s", key)
		}
	}
	before, after = maps.Clone(before), maps.Clone(after)
	for _, key := range []string{"create_token_digest", "owned_create_token_digest", "tags_all"} {
		delete(before, key)
		delete(after, key)
	}
	if !reflect.DeepEqual(before, after) {
		p.t.Fatal("retag changed more than the token digests and tags_all")
	}
}

// tagChanges sets the team tag and clears it with an explicit empty map twice.
// Each apply must preserve the cluster UID and leave a clean plan.
func (s *sharedCluster) tagChanges() {
	p := s.held
	p.writeModule("\nvariable \"tags\" {\n  type    = map(string)\n  default = {}\n}\n")
	writeFile(p.t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf("resource %q \"test\" {\n  tags = var.tags\n}\n", clusterType))
	for _, step := range []struct {
		name string
		tags map[string]string
	}{
		{"set-tags", map[string]string{"team": "operations"}},
		{"clear-tags", map[string]string{}},
		{"set-tags-again", map[string]string{"team": "operations"}},
		{"clear-tags-again", map[string]string{}},
	} {
		p.addEnv("TF_VAR_tags", string(mustJSON(p.t, step.tags)))
		start := p.recorder.mark()
		_, plan := p.plan(step.name, 0)
		p.requireActions(step.name, plan, "update")
		p.requireNoWrites(start, step.name+" plan")
		p.apply(step.name)
		s.requireTeam(step.name, step.tags)
		if got := p.checkState(s.uid, "active").attributes.Tags; !maps.Equal(got, step.tags) {
			p.t.Fatalf("%s left state tags at %v, want %v", step.name, got, step.tags)
		}
		_, settled := p.plan(step.name+"-settled", 0, "-detailed-exitcode")
		p.requireActions(step.name+" settled", settled)
	}
	p.requireCreates(1)
	s.tags = p.observe().Tags
}

func (s *sharedCluster) requireTeam(step string, want map[string]string) {
	s.t.Helper()
	row := s.observe()
	if row.UID != s.uid {
		s.t.Fatalf("%s changed the platform UID from %s to %s", step, s.uid, row.UID)
	}
	if row.Tags[createTokenKey] != s.old {
		s.t.Fatalf("%s changed or lost the cluster's create token", step)
	}
	expected := maps.Clone(want)
	for _, key := range []string{createTokenKey, receiptTag} {
		if value, ok := s.tags[key]; ok {
			expected[key] = value
		}
	}
	if !maps.Equal(row.Tags, expected) {
		s.t.Fatalf("%s left unexpected platform tags", step)
	}
}

func (s *sharedCluster) otherID() {
	fresh := s.emptyState()
	fresh.addEnv("TF_VAR_cluster_id", s.name+"x")
	s.planNothing(fresh, "ID")
}

func (s *sharedCluster) otherProject() {
	project := "example"
	if realAPI {
		project = os.Getenv("ACC_REAL_TOKEN_SCOPE_PROJECT")
	}
	if project == "" {
		skipTest(s.t, "the project check needs ACC_REAL_TOKEN_SCOPE_PROJECT naming a second authorized project in the same region")
	}
	if project == accProject {
		s.t.Fatal("ACC_REAL_TOKEN_SCOPE_PROJECT has to name a different project")
	}
	fresh := s.emptyState()
	useKindTokenScopeCredential(s.t, fresh.cliRun)
	fresh.addEnv("TF_VAR_project", project)
	s.planNothing(fresh, "project")
}

// planNothing plans and applies a run that carries the cluster's token under
// another ID or project, where the token has to match nothing.
func (s *sharedCluster) planNothing(fresh *pipelineRun, scope string) {
	s.t.Helper()
	fresh.init()
	fresh.requireNoManagedState()
	start := fresh.recorder.mark()
	fresh.recordsNothing("wrong-scope", "There is no cluster")
	s.requireOnlyClusterReads(start)
	s.requireUnchanged("the plan for another " + scope)
	fresh.verifyBackend()
}

func (s *sharedCluster) otherRegion() {
	region := realOr(realOtherRegion, "eu-west-1")
	if region == accRegion {
		region = "us-east-1"
	}
	fresh := s.emptyState()
	fresh.addEnv("TF_VAR_region", region)
	fresh.addEnv("TF_VAR_adopt_only", "false")
	fresh.init()
	fresh.requireNoManagedState()
	start := fresh.recorder.mark()
	out, _ := fresh.plan("wrong-scope", 1)
	mustSay(s.t, "region refusal", out, "The cluster type is in another region", region, accRegion)
	fresh.requireNoManagedState()
	s.requireOnlyClusterReads(start)
	s.requireUnchanged("the plan for another region")
	fresh.verifyBackend()
}

func (s *sharedCluster) wrongToken() {
	fresh := s.emptyState()
	fresh.useToken(pipelineRandomHex(s.t, 32))
	s.refuseAdoption(fresh, "its create token does not exactly match")
}

// missingToken takes the token and every other tag off the cluster, which
// leaves it as one that was created outside Terraform.
func (s *sharedCluster) missingToken() {
	fresh := s.emptyState()
	s.setTags(map[string]string{})
	s.refuseAdoption(fresh, "it carries no create token, so it cannot exactly match")
	s.setTags(s.tags)
	s.requireUnchanged("taking the token off and putting it back")
}

func (s *sharedCluster) refuseAdoption(fresh *pipelineRun, why string) {
	s.t.Helper()
	before := s.observe()
	fresh.init()
	start := fresh.recorder.mark()
	fresh.recordsNothing("adopt", "Nothing shows that cluster", why, "choose another `id`")
	fresh.requireNoManagedState()
	fresh.refuseCreateOverAnother(s.uid, why)
	if row := s.observe(); row.UID != s.uid || !maps.Equal(row.Tags, before.Tags) {
		s.t.Fatalf("the teardown left UID %s, want %s, with its tags kept = %t", row.UID, s.uid, maps.Equal(row.Tags, before.Tags))
	}
	fresh.requireNoWrites(start, "provenance refusal")
	s.requireOnlyClusterReads(start)
	fresh.requireCreates(1 + s.refused)
	fresh.verifyBackend()
}

// adoptAndDestroy is the one destroy the shared cluster gets. It has a version
// configured that an update would refuse, and its first DELETE goes unanswered.
func (s *sharedCluster) adoptAndDestroy() {
	p := s.held
	s.adoptOnlyOff()
	if s.earlier != "" {
		p.addEnv("TF_VAR_cluster_type", s.earlier)
	}
	_, plan := p.adopt()
	p.requireActions("adopt", plan, "update")
	p.checkDisplay(s.uid, s.display)
	p.withUnansweredWrite(unansweredDelete, func() { p.destroy(s.uid) })
	p.requireCreates(1 + s.refused)
}

func TestSharedClusterRunsEveryNamedCheck(t *testing.T) {
	t.Parallel()
	var got []string
	for _, check := range sharedChecks() {
		got = append(got, testmatrix.PipelineSharedClusterTest+"/"+check.name)
	}
	if want := testmatrix.SharedClusterChecks(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("the shared cluster test runs %v, and a release requires %v", got, want)
	}
}

func TestSharedClusterChecksBeforeStateRemoval(t *testing.T) {
	t.Parallel()
	var names []string
	for _, check := range sharedChecks() {
		names = append(names, check.name)
	}
	retag := slices.Index(names, testmatrix.SharedOlderCluster)
	if retag != slices.Index(names, testmatrix.SharedMove)+1 {
		t.Fatal("change the token right after the move with tags unset")
	}
	remove := slices.Index(names, testmatrix.SharedRecovery)
	for _, check := range []string{testmatrix.SharedTags, testmatrix.SharedRename, testmatrix.SharedRefusedVersion, testmatrix.SharedTakenID} {
		if at := slices.Index(names, check); at <= retag || at >= remove {
			t.Errorf("%s must run on the moved row before state removal", check)
		}
	}
}
