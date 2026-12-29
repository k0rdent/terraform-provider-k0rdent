//go:build unix

package acceptance

import (
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/k0rdent"
)

func TestMergedRenamePlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "checks saved plans on the fake")
	p := newPipelineRun(t, "rename-proof")
	defer p.verifyBackend()
	s := sharedCluster{pipelineRun: p, held: p, uid: p.create(), tags: p.observe().Tags}
	s.unansweredRename()
	settled := p.readSavedPlan("settled-rename")
	p.requireActions("after rename", settled)
	after, ok := pipelineManagedChanges(settled)[0].Change.After.(map[string]any)
	if !ok || after["adopt_only"] != false {
		t.Fatal("checked adoption instead of a normal plan")
	}
}

func TestMergedGuardPlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "checks a saved plan on an affected version")
	p := newPipelineRun(t, "guard-proof")
	defer p.verifyBackend()
	p.addEnv("K0RDENT_API_VERSION", "v1.3.1")
	p.addEnv("TF_VAR_display_name", p.name+"-renamed")
	pools := p.poolsBesideACompanion(0, 2)
	uid := p.createInterruptedWriteFixture(0)
	p.refuseToGrowEmptyPool(uid, pools)
	change := pipelineManagedChanges(p.readSavedPlan("grow-empty-pool"))[0].Change
	before, hadBefore := change.Before.(map[string]any)
	after, hadAfter := change.After.(map[string]any)
	if !hadBefore || !hadAfter {
		t.Fatal("guard plan is missing its before or after state")
	}
	if before["display_name"] == after["display_name"] {
		t.Fatal("guard plan has no rename")
	}
}

func TestMergedRejectsDrift(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "deliberately gives a check the wrong fixture")
	if os.Getenv("TF_ACC") == "" {
		skipTest(t, "needs the local fake")
	}
	const fault = "ACC_MERGED_FAULT"
	if name := os.Getenv(fault); name != "" {
		p := newPipelineRun(t, "drift")
		defer p.verifyBackend()
		s := sharedCluster{pipelineRun: p, held: p, old: p.token, uid: p.create(), tags: p.observe().Tags}
		if name == "relative" {
			s.absoluteClusterType()
			return
		}
		extra := maps.Clone(s.tags)
		extra["unexpected"] = "external"
		s.setTags(extra)
		s.requireTeam("cleared", map[string]string{})
		return
	}
	for name, want := range map[string]string{"relative": "absolute cluster type in state", "extra": "unexpected platform tags"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestMergedRejectsDrift$", "-test.v")
		cmd.Env = append(quietEnviron(), fault+"="+name)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), want) {
			t.Errorf("%s: want failure containing %q, got %v\n%s", name, want, err, out)
		}
	}
}

func TestMergedScaleControlPlane(t *testing.T) {
	t.Parallel()
	for _, count := range []*int32{new(int32(1)), nil, new(int32(3))} {
		template := k0rdent.ClusterType{K8s: &k0rdent.ClusterTypeK8s{}, NodePools: []k0rdent.ClusterTypeNodePool{
			{Id: accWorkerPool, Role: k0rdent.NodePoolRoleWorker},
			{Id: "system", Role: k0rdent.NodePoolRoleWorker},
			{Id: "api", Role: k0rdent.NodePoolRoleControlPlane, NodeCountDefault: count},
		}}
		template.K8s.ControlPlane.Type = k0rdent.ControlPlaneTypeStandalone
		template.K8s.ControlPlane.Replicas = 1
		p := &pipelineRun{cliRun: &cliRun{t: t}}
		pools := p.configureScalePools(template, 0, 1, "system")
		for _, workers := range []int{0, 1, 0} {
			p.setInterruptedWritePools(interruptedWriteWorkers(pools, workers))
			if pools["api"]["node_count"] != 1 {
				t.Fatal("lost the platform assertion for the control plane")
			}
			want := map[string]map[string]int{accWorkerPool: {"node_count": workers}, "system": {"node_count": 1}}
			if count == nil || *count != 1 {
				want["api"] = map[string]int{"node_count": 1}
			}
			if got := p.env[len(p.env)-1]; got != "TF_VAR_node_pool="+string(mustJSON(t, want)) {
				t.Errorf("configured %s, want %v", got, want)
			}
		}
	}
}
