package acceptance

import (
	"encoding/json"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAccSecurity_TagChangeAfterPlan(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const id = "acc-tag-after-plan"
	c := newCLIRun(t)
	config := securityGroupConfig(id, false)
	c.write(config)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	c.write(strings.Replace(config, `team = "ml"`, `team = "new"`, 1))
	c.must("plan", "-out=change")

	path := securityGroupPath(map[string]string{"id": id, "region": accRegion, "project": accProject})
	tags := fakeTags(t, path)
	tags["external"] = "outside"
	body, err := json.Marshal(map[string]any{"tags": tags})
	if err != nil {
		t.Fatal(err)
	}
	if err := patchFake(path, string(body)); err != nil {
		t.Fatal(err)
	}
	c.must("apply", "change")
	if got := fakeTags(t, path); got["team"] != "new" || got["external"] != "outside" {
		t.Errorf("saved plan lost a tag, got %v", got)
	}
}

func TestAccSecurity_PriorOwnershipTags(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "the test seeds prior ownership tags in local state")
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	const id = "acc-tag-prior"
	c := newCLIRun(t)
	config := strings.Replace(securityGroupConfig(id, false), "  display_name", "  create_token = \"acc-prior-create\"\n  display_name", 1)
	c.write(config)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	path := securityGroupPath(map[string]string{"id": id, "region": accRegion, "project": accProject})
	before := fakeTags(t, path)
	if before[createTokenKey] == "" || before[receiptTag] == "" {
		t.Fatal("missing ownership", before)
	}

	// Simulate a prior tags_all that includes the two live ownership keys.
	// Normal refresh filters them out, so keep this prior for the saved plan.
	var state map[string]json.RawMessage
	var resources, instances []map[string]json.RawMessage
	var attrs map[string]json.RawMessage
	if json.Unmarshal([]byte(c.must("state", "pull")), &state) != nil ||
		json.Unmarshal(state["resources"], &resources) != nil || len(resources) != 1 ||
		json.Unmarshal(resources[0]["instances"], &instances) != nil || len(instances) != 1 ||
		json.Unmarshal(instances[0]["attributes"], &attrs) != nil || attrs == nil {
		t.Fatal("expected a single security group in local state")
	}
	attrs["tags_all"] = mustJSON(t, before)
	instances[0]["attributes"] = mustJSON(t, attrs)
	resources[0]["instances"] = mustJSON(t, instances)
	state["resources"] = mustJSON(t, resources)
	writeFile(t, filepath.Join(c.dir, "terraform.tfstate"), string(mustJSON(t, state)))
	c.write(strings.Replace(config, `team = "ml"`, `team = "updated"`, 1))
	c.must("plan", "-refresh=false", "-out=retag")
	out, code := c.runCode("apply", "retag")
	got := fakeTags(t, path)
	if got[createTokenKey] != before[createTokenKey] || got[receiptTag] != before[receiptTag] {
		if err := patchFake(path, string(mustJSON(t, map[string]any{"tags": before}))); err != nil {
			t.Error(err)
		}
		t.Errorf("lost ownership: %v", got)
	}
	if code != 0 || got["team"] != "updated" {
		t.Errorf("apply exited %d: %s", code, out)
	}
}
