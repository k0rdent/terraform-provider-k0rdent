package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
)

// TestAccPipeline_DeleteWithARefusedVersion leaves a rejected downgrade
// configured during destroy. The original state applies its destroy plan
// without first adopting the cluster. Two other states save destroy plans
// before deletion and drop their rows afterwards. One adopts into empty state
// after runner loss. The other adopts into a copy that already contains the
// cluster.
func TestAccPipeline_DeleteWithARefusedVersion(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "refused-version")
	defer p.verifyBackend()
	versions := p.availableVersions()
	earlier, current := versions[0], versions[len(versions)-1]
	p.addEnv("TF_VAR_cluster_type", current)
	uid := p.create()
	if got := p.observe().ClusterType; !strings.HasSuffix(got, current) {
		t.Fatalf("the platform bound cluster type %q, want the newer version %q", got, current)
	}
	p.addEnv("TF_VAR_cluster_type", earlier)
	config, vars := p.failedInputs()
	p.refuseVersion(uid, current)

	empty, holding := p.withEmptyState(), p.withCopiedState()
	empty.init()
	empty.adoptLostWithARefusedVersion(uid, current)
	holding.adoptWithARefusedVersion(uid, earlier, current)
	others := []*pipelineRun{empty, holding}
	for _, other := range others {
		defer other.verifyBackend()
		other.planDestroy("destroy-adopted", uid)
	}

	p.planDestroy("destroy-while-refused", uid)
	start := p.recorder.mark()
	p.applyDestroy("destroy-while-refused", uid, p.apply)
	p.requireFailedInputs(config, vars)
	p.requireOneAcceptedDelete(start)

	for _, other := range others {
		adopted, inputs := other.failedInputs()
		start = p.recorder.mark()
		other.applyDestroy("destroy-adopted", uid, other.applyOld)
		other.requireFailedInputs(adopted, inputs)
		p.requireNoWrites(start, "the destroy of a cluster that's gone")
	}
	p.requireCreates(1)
}

// refuseVersion plans and applies the configured version as an ordinary run does.
// The plan names the refusal, and the apply fails with it. Neither sends a write.
func (p *pipelineRun) refuseVersion(uid, bound string) {
	p.t.Helper()
	start := p.recorder.mark()
	out, plan := p.plan("refused-version", 0)
	mustSay(p.t, "plan with a refused version", out, "Warning: "+versionRefused, "forward-only")
	p.requireActions("plan with a refused version", plan, "update")
	refused := p.applyExpect("refused-version", 1)
	mustSay(p.t, "apply with a refused version", refused, "Error: "+versionRefused, "forward-only", "This apply sent nothing that changes the cluster")
	p.requireNoWrites(start, "the refused version")
	p.checkState(uid, "active")
	if row := p.observe(); row.UID != uid || row.State != "active" || !strings.HasSuffix(row.ClusterType, bound) {
		p.t.Fatalf("the refused version left UID %s %s on %q, want %s active on %q", row.UID, row.State, row.ClusterType, uid, bound)
	}
}

// requireOneAcceptedDelete allows deletes the platform refused before the one it took.
func (p *pipelineRun) requireOneAcceptedDelete(start int) {
	p.t.Helper()
	writes := p.recorder.writesSince(start)
	accepted := 0
	for _, write := range writes {
		if write.method != http.MethodDelete || write.path != p.path {
			p.t.Fatalf("the destroy sent %v, want only deletes of %s", writes, p.path)
		}
		if write.status >= 200 && write.status < 300 {
			accepted++
		}
	}
	if accepted != 1 {
		p.t.Fatalf("the destroy sent %v, want one accepted delete", writes)
	}
}

// availableVersions lists references to the cluster type's available versions,
// the oldest first. The tests that use it need two.
func (p *pipelineRun) availableVersions() []string {
	p.t.Helper()
	ctx, cancel := p.readContext()
	defer cancel()
	_, raw := p.api(ctx, http.MethodGet, clusterTypeRef+"/versions?status=available", nil, http.StatusOK)
	var listed struct {
		Versions []struct {
			VersionID string `json:"versionId"`
			Version   int    `json:"version"`
			Status    string `json:"status"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		p.t.Fatal(err)
	}
	sort.Slice(listed.Versions, func(i, j int) bool { return listed.Versions[i].Version < listed.Versions[j].Version })
	var refs []string
	for _, version := range listed.Versions {
		if version.Status == "available" {
			refs = append(refs, clusterTypeRef+"/versions/"+version.VersionID)
		}
	}
	if len(refs) < 2 {
		if realAPI {
			skipTest(p.t, fmt.Sprintf("%s has %d available versions, need at least two", clusterTypeRef, len(refs)))
		}
		p.t.Fatalf("available versions = %d, want at least two", len(refs))
	}
	return refs
}

// adoptWithARefusedVersion adopts the cluster with an earlier version
// configured. State pins the live version because the provider would reject a
// downgrade.
func (p *pipelineRun) adoptWithARefusedVersion(uid, earlier, bound string) {
	p.t.Helper()
	p.addEnv("TF_VAR_cluster_type", earlier)
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("adopt", 0)
	mustSay(p.t, "adopt plan", out, "Adopt-only doesn't send `cluster_type`")
	p.requireActions("adopt", plan, "update")
	managed := pipelineManagedChanges(plan)
	if len(managed) != 1 {
		p.t.Fatalf("adopt managed changes = %+v, want one update", managed)
	}
	after, ok := managed[0].Change.After.(map[string]any)
	if !ok {
		p.t.Fatalf("adopt after value isn't an object: %+v", managed[0].Change.After)
	}
	kept, ok := after["cluster_type"].(string)
	if !ok || !strings.HasSuffix(kept, bound) {
		p.t.Fatalf("adopt retains cluster type %q, want the bound version %q", kept, bound)
	}
	p.apply("adopt")
	p.requireNoWrites(start, "refused-version adoption")
	p.checkState(uid, "active")
	if got := p.observe().ClusterType; !strings.HasSuffix(got, bound) {
		p.t.Fatalf("adoption changed the bound cluster type to %q, want %q", got, bound)
	}
}

// adoptLostWithARefusedVersion adopts the cluster into an empty state with the
// configured version refused. The cluster stays on the version it's bound to.
func (p *pipelineRun) adoptLostWithARefusedVersion(uid, bound string) {
	p.t.Helper()
	p.requireNoManagedState()
	start := p.recorder.mark()
	p.planAdoption("adopt", uid)
	p.apply("adopt")
	p.requireNoWrites(start, "refused-version adoption into an empty state")
	p.checkState(uid, "active")
	if row := p.observe(); row.UID != uid || !strings.HasSuffix(row.ClusterType, bound) {
		p.t.Fatalf("the adoption left UID %s on %q, want %s on %q", row.UID, row.ClusterType, uid, bound)
	}
}
