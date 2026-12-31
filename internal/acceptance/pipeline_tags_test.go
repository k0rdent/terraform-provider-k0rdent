package acceptance

import (
	"fmt"
	"maps"
	"path/filepath"
	"testing"
)

func TestAccPipeline_TagChangesKeepTheCreateToken(t *testing.T) {
	t.Parallel()
	p := newPipelineRun(t, "tag-changes")
	defer p.verifyBackend()
	p.writeModule(`
variable "tags" {
  type    = map(string)
  default = {}
}
`)
	writeFile(t, filepath.Join(p.dir, "tags_override.tf"), fmt.Sprintf(`

resource %q "test" {
  tags = var.tags
}
`, clusterType))
	uid := p.create()
	for _, step := range []struct {
		name string
		tags map[string]string
	}{
		{name: "set-tags", tags: map[string]string{"team": "operations"}},
		{name: "clear-tags", tags: map[string]string{}},
	} {
		p.addEnv("TF_VAR_tags", string(mustJSON(t, step.tags)))
		tokenLimit := func() {}
		if step.name == "set-tags" {
			tokenLimit = p.meetTokenLimit()
		}
		start := p.recorder.mark()
		_, plan := p.plan(step.name, 0)
		tokenLimit()
		p.requireActions(step.name, plan, "update")
		p.requireNoWrites(start, step.name+" plan")
		p.apply(step.name)

		cluster := p.observe()
		if cluster.UID != uid {
			t.Fatalf("%s changed the platform UID from %s to %s", step.name, uid, cluster.UID)
		}
		if cluster.Tags[createTokenKey] != p.token {
			t.Fatalf("%s changed or lost the cluster's create token", step.name)
		}
		want, wantPresent := step.tags["team"]
		if got, present := cluster.Tags["team"]; got != want || present != wantPresent {
			t.Fatalf("%s left the platform team tag at %q (present: %t), want %q (present: %t)", step.name, got, present, want, wantPresent)
		}
		if got := p.checkState(uid, "active").attributes.Tags; !maps.Equal(got, step.tags) {
			t.Fatalf("%s left state tags at %v, want %v", step.name, got, step.tags)
		}
		_, settled := p.plan(step.name+"-settled", 0, "-detailed-exitcode")
		p.requireActions(step.name+" settled", settled)
	}
	p.adopt()
	p.destroy(uid)
	p.requireCreates(1)
}
