package acceptance

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Early bug finding only, not release proof. It runs the checks of six
// pipeline cases that leave the cluster alone on one cluster, because a
// hardware cluster takes about three hours to build and destroy.
func TestAccPipeline_SharedCluster(t *testing.T) { //nolint:paralleltest // real cases take turns holding capacity
	p := newPipelineRun(t, "shared", true)
	defer p.verifyBackend()
	old := pipelineRandomHex(t, 32)
	p.addEnv("TF_VAR_create_token", old)
	// A create that fails leaves a cluster with the older token, which the
	// run's own cleanup would refuse as someone else's.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if row := p.read(ctx); row != nil && row.Tags[createTokenKey] == old {
			p.owned[row.UID] = true
		}
	})
	uid := p.create(false)

	ok := t.Run("move to the keyed address", func(t *testing.T) { sharedMove(sharedStep(p, t), uid) }) &&
		t.Run("new token on an older cluster", func(t *testing.T) { sharedRetag(sharedStep(p, t), uid, old) }) &&
		t.Run("tag changes keep the token", func(t *testing.T) { sharedTags(sharedStep(p, t), uid) }) &&
		t.Run("token scope", func(t *testing.T) { sharedScope(sharedStep(p, t), uid) }) &&
		t.Run("wrong token", func(t *testing.T) { sharedWrongToken(sharedStep(p, t), uid) })
	if !ok {
		t.Fatal("a shared step failed, so cleanup deletes the cluster")
	}
	_, plan := p.adopt()
	p.requireActions("adopt", plan, "update")
	p.destroy(1, uid)
	p.requireCreates(1)
}

// sharedStep reports to t for one step. The settings a step changes stay.
func sharedStep(p *pipelineRun, t *testing.T) *pipelineRun {
	parent := p.t
	p.t = t
	t.Cleanup(func() { p.t = parent })
	return p
}

func sharedMove(p *pipelineRun, uid string) {
	p.writeModule(false, pipelineMovedBlock(p.name))
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	_, plan := p.plan("move", 0)
	managed := pipelineManagedChanges(plan)
	if len(managed) != 1 || managed[0].Change.Importing != nil || managed[0].PreviousAddress != clusterType+".test" ||
		managed[0].Address != p.keyedAddress() || !managed[0].Change.Actions.NoOp() && !managed[0].Change.Actions.Update() {
		p.t.Fatalf("the address move has the wrong managed change: %+v", managed)
	}
	p.apply("move")
	p.requireNoWrites(start, "address move")
	p.checkState(uid, "active", true)
}

func sharedRetag(p *pipelineRun, uid, old string) {
	if got := p.observe().Tags[createTokenKey]; got != old {
		p.t.Fatal("the cluster doesn't carry the older token")
	}
	p.addEnv("TF_VAR_adopt_only", "false")
	p.addEnv("TF_VAR_create_token", p.token)
	out, plan := p.plan("retag", 0)
	p.requireActions("retag", plan, "update")
	mustSay(p.t, "retag plan", out, "create token tag will be written")
	start := p.recorder.mark()
	p.apply("retag")
	patches := 0
	for _, write := range p.recorder.writesSince(start) {
		if write.method != http.MethodPatch || write.path != p.path || write.status/100 != 2 {
			p.t.Fatalf("retag sent %+v", write)
		}
		patches++
	}
	if row := p.observe(); patches != 1 || row.UID != uid || row.Tags[createTokenKey] != p.token {
		p.t.Fatalf("retag sent %d PATCHes and left UID %s, token written %t", patches, row.UID, row.Tags[createTokenKey] == p.token)
	}
	_, settled := p.plan("retag-settled", 0)
	p.requireActions("retag settled", settled)
	p.expect(0, "state", "rm", p.keyedAddress())
	p.requireNoManagedState()
	p.addEnv("TF_VAR_adopt_only", "true")
	start = p.recorder.mark()
	p.plan("recover", 0)
	p.apply("recover")
	p.requireNoWrites(start, "recovery adoption")
	p.checkState(uid, "active", true)
}

func sharedTags(p *pipelineRun, uid string) {
	p.addEnv("TF_VAR_adopt_only", "false")
	p.writeModule(false, "\nvariable \"tags\" {\n  type    = map(string)\n  default = {}\n}\n")
	writeFile(p.t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf("resource %q \"test\" {\n  tags = var.tags\n}\n", clusterType))
	for _, tags := range []map[string]string{{"team": "operations"}, {}} {
		name := fmt.Sprintf("tags-%d", len(tags))
		p.addEnv("TF_VAR_tags", string(mustJSON(p.t, tags)))
		_, plan := p.plan(name, 0)
		p.requireActions(name, plan, "update")
		p.apply(name)
		row := p.observe()
		got, present := row.Tags["team"]
		if row.UID != uid || row.Tags[createTokenKey] != p.token || got != tags["team"] || present != (len(tags) == 1) {
			p.t.Fatalf("%s left UID %s, token kept %t, team %q", name, row.UID, row.Tags[createTokenKey] == p.token, got)
		}
		if state := p.checkState(uid, "active", true).attributes.Tags; !maps.Equal(state, tags) {
			p.t.Fatalf("%s left state tags at %v", name, state)
		}
		_, settled := p.plan(name+"-settled", 0, "-detailed-exitcode")
		p.requireActions(name+" settled", settled)
	}
}

// sharedFresh is a run with empty state that knows the cluster's token.
func sharedFresh(p *pipelineRun) *pipelineRun {
	fresh := p.newDirectory()
	fresh.t = p.t
	fresh.backend = newPipelineStateBackend(p.t)
	fresh.backend.attach(fresh.cliRun, "/"+fresh.name)
	fresh.addEnv("TF_VAR_adopt_only", "true")
	return fresh
}

func (p *pipelineRun) requireOnlyClusterReads(start int) {
	p.t.Helper()
	for _, req := range p.recorder.snapshot()[start:] {
		if req.method != http.MethodGet && strings.Contains(req.path, "/compute/clusters") {
			p.t.Fatalf("sent a cluster write: %v", req)
		}
	}
}

func sharedScope(p *pipelineRun, uid string) {
	otherID := sharedFresh(p)
	otherID.addEnv("TF_VAR_cluster_id", p.name+"x")
	otherID.init()
	start := p.recorder.mark()
	_, plan := otherID.plan("wrong-scope", 0)
	if len(pipelineManagedChanges(plan)) != 0 {
		p.t.Fatal("the token matched another ID")
	}
	otherID.apply("wrong-scope")
	otherID.requireNoManagedState()
	otherID.verifyBackend()

	otherRegion := sharedFresh(p)
	region := realOr(realOtherRegion, "eu-west-1")
	otherRegion.addEnv("TF_VAR_region", region)
	otherRegion.addEnv("TF_VAR_adopt_only", "false")
	otherRegion.init()
	out, _ := otherRegion.plan("wrong-region", 1)
	mustSay(p.t, "region refusal", out, "The cluster type is in another region", region, accRegion)
	otherRegion.verifyBackend()
	p.requireOnlyClusterReads(start)
	if row := p.observe(); row.UID != uid || row.Tags[createTokenKey] != p.token {
		p.t.Fatal("the scope checks changed the cluster")
	}
}

func sharedWrongToken(p *pipelineRun, uid string) {
	wrong := sharedFresh(p)
	wrong.addEnv("TF_VAR_create_token", pipelineRandomHex(p.t, 32))
	wrong.init()
	start := p.recorder.mark()
	out, _ := wrong.plan("adopt", 1)
	mustSay(p.t, "wrong token refusal", out, "its create token differs", "pass the original `create_token`", "choose another `id`")
	wrong.requireNoManagedState()
	wrong.verifyBackend()
	p.requireOnlyClusterReads(start)
	if got := p.observe().UID; got != uid {
		p.t.Fatalf("the refused plan changed UID to %s", got)
	}
}
