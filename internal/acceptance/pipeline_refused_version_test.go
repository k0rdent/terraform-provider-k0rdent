package acceptance

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestAccPipeline_DeleteWithARefusedVersion(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "refused-version", false)
	defer p.verifyBackend()

	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	_, raw := p.api(ctx, http.MethodGet, clusterTypeRef+"/versions?status=available", nil, http.StatusOK)
	cancel()
	var listed struct {
		Versions []struct {
			VersionID string `json:"versionId"`
			Version   int    `json:"version"`
			Status    string `json:"status"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	versions := listed.Versions[:0]
	for _, version := range listed.Versions {
		if version.Status == "available" {
			versions = append(versions, version)
		}
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i].Version < versions[j].Version })
	if len(versions) < 2 {
		if realAPI {
			skipTest(t, fmt.Sprintf("%s has %d available versions, need at least two", clusterTypeRef, len(versions)))
		}
		t.Fatalf("available versions = %d, want at least two", len(versions))
	}
	current := clusterTypeRef + "/versions/" + versions[len(versions)-1].VersionID
	earlier := clusterTypeRef + "/versions/" + versions[0].VersionID
	p.addEnv("TF_VAR_cluster_type", current)
	uid := p.create(true)
	if got := p.observe().ClusterType; !strings.HasSuffix(got, current) {
		t.Fatalf("the platform bound cluster type %q, want the newer version %q", got, current)
	}

	p.addEnv("TF_VAR_cluster_type", earlier)
	p.addEnv("TF_VAR_adopt_only", "true")
	start := p.recorder.mark()
	out, plan := p.plan("adopt", 0)
	mustSay(t, "adopt plan", out, "keeps the platform value for `cluster_type`")
	p.requireActions("adopt", plan, "update")
	managed := pipelineManagedChanges(plan)
	if len(managed) != 1 {
		t.Fatalf("adopt managed changes = %+v, want one update", managed)
	}
	after, ok := managed[0].Change.After.(map[string]any)
	if !ok {
		t.Fatalf("adopt after value isn't an object: %+v", managed[0].Change.After)
	}
	bound, ok := after["cluster_type"].(string)
	if !ok || !strings.HasSuffix(bound, current) {
		t.Fatalf("adopt retains cluster type %q, want the bound version %q", bound, current)
	}
	p.apply("adopt")
	p.requireNoWrites(start, "refused-version adoption")
	p.checkState(uid, "active", true)
	if got := p.observe().ClusterType; !strings.HasSuffix(got, current) {
		t.Fatalf("adoption changed the bound cluster type to %q, want %q", got, current)
	}
	p.destroy(1, uid)
	p.requireCreates(1)
}
