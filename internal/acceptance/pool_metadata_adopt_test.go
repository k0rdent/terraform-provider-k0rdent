package acceptance

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"testing"
)

// adoptPoolSetsConfig is a cluster on the mixed type with a durable create
// token, whose cpu-workers pool is written as fields. It is adopt-only when
// adopt is true.
func adoptPoolSetsConfig(name, fields string, adopt bool) string {
	adoptOnly := ""
	if adopt {
		adoptOnly = "\n  adopt_only        = true"
	}
	return formatHCL(fmt.Sprintf(`
resource %q "test" {
  id                = %q
  cluster_type      = %q
  display_name      = "acceptance"
  create_token      = "acc-pool-sets-adopt-token"
  on_create_timeout = "keep"%s
  node_pool = {
    "control-plane" = { node_count = 1 }
    "cpu-workers"   = { node_count = 1, %s }
    "gpu-workers"   = { node_count = 0 }
  }
}
`, clusterType, name, mixedVersionRef, adoptOnly, fields))
}

// An adopt-only apply keeps the cluster as it is and sends nothing. Its plan
// keeps the pool's `labels`, `taints` and `effective_taints` as the last read
// recorded them, whatever the configuration sets, so state records the sets
// the platform has and a refresh finds nothing to change. With `adopt_only`
// off again the configured sets plan as a change, and one PATCH sends them.
func TestAccCluster_AdoptOnlyKeepsThePoolSets(t *testing.T) {
	fakeOnly(t, "it reads each pool's labels and taints back from the fake")
	t.Parallel()
	const name = "acc-pool-sets-adopt-only"
	s := &taintsScenario{t: t, tr: newLifecycleTrace(t, name), name: name, pool: "cpu-workers", ref: mixedVersionRef, display: "acceptance", count: 1}
	t.Cleanup(func() {
		if out, code := s.tr.c.runCode("destroy", "-auto-approve"); code != 0 {
			t.Errorf("destroy exited %d:\n%s", code, out)
		}
	})
	const kept, wanted = `labels = { role = "kept" }`, `labels = { role = "wanted" }, ` + writtenTaints
	s.tr.c.write(adoptPoolSetsConfig(name, kept, false))
	s.command("apply", "-auto-approve")

	s.tr.c.write(adoptPoolSetsConfig(name, wanted, true))
	if code, writes := s.command("plan", "-detailed-exitcode", "-out=taints.tfplan"); code != 2 || len(writes) != 0 {
		t.Fatalf("the adopt-only plan exited %d and sent %v, want 2 for `adopt_only` and nothing sent", code, writes)
	}
	if action, fields := s.plannedFields("labels", "taints", "effective_taints"); action != "update" ||
		!slices.Equal(fields, []string{`{"role":"kept"}`, "null", "null"}) {
		t.Errorf("the adopt-only plan is %s with labels, taints and effective_taints %v, want an update that keeps the read sets", action, fields)
	}
	if _, writes := s.command("apply", "taints.tfplan"); len(writes) != 0 {
		t.Errorf("the adopt-only apply sent %v, want nothing", writes)
	}
	if got := platformLabels(t, s); !maps.Equal(got, map[string]string{"role": "kept"}) || len(s.platform()) != 0 {
		t.Errorf("the platform's pool has labels %v and taints %v after the adopt-only apply, want them unchanged", got, s.platform())
	}
	if code, writes := s.command("plan", "-refresh-only", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
		t.Errorf("the refresh-only plan after the adopt-only apply exited %d and sent %v, want state already at the platform's sets", code, writes)
	}

	s.tr.c.write(adoptPoolSetsConfig(name, wanted, false))
	if code, writes := s.command("plan", "-detailed-exitcode", "-out=taints.tfplan"); code != 2 || len(writes) != 0 {
		t.Fatalf("the plan without adopt_only exited %d and sent %v, want 2 and nothing sent", code, writes)
	}
	if _, fields := s.plannedFields("labels", "taints", "effective_taints"); !slices.Equal(fields, []string{`{"role":"wanted"}`, writtenJSON, writtenJSON}) {
		t.Errorf("the plan without adopt_only has labels, taints and effective_taints %v, want the configured sets", fields)
	}
	_, writes := s.command("apply", "taints.tfplan")
	want := patchBody(name, "202", `{"nodePools":[{"id":"cpu-workers","labels":{"role":"wanted"},"taints":`+writtenJSON+`}]}`)
	if got := sentPoolMetadata(writes); len(got) != 1 || !regexp.MustCompile(want).MatchString(got[0]) {
		t.Errorf("the apply without adopt_only sent %v, want one write matching %s", got, want)
	}
	if got := platformLabels(t, s); !maps.Equal(got, map[string]string{"role": "wanted"}) || !slices.Equal(s.platform(), []string{"dedicated=cpu:NoSchedule"}) {
		t.Errorf("the platform's pool has labels %v and taints %v, want the configured sets", got, s.platform())
	}
	if code, writes := s.command("plan", "-detailed-exitcode"); code != 0 || len(writes) != 0 {
		t.Errorf("the next plan exited %d and sent %v, want an empty plan", code, writes)
	}
}
