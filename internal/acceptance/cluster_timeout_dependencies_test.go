package acceptance

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestAccCluster_KeptTimeoutResumeDependencies(t *testing.T) { //nolint:paralleltest // Counts creates on the shared fake.
	fakeOnly(t, countsServed)
	const (
		name     = "acc-kept-timeout-dependencies"
		control  = "terraform_data.control"
		consumer = "terraform_data.consumer"
	)
	path := clusterAPIPath(name)
	addr := clusterType + ".test"
	c := newCLIRunWithConfig(t, func() string { return pipelineFastMirror.rc(t) })
	c.addEnv("TF_PLUGIN_CACHE_DIR", "")
	t.Cleanup(func() { cancelAndRemoveFromFake(t, name) })
	creates := countRequests(t, http.MethodPost, clusterCollection)
	patches := countRequests(t, http.MethodPatch, path)
	deletes := countRequests(t, http.MethodDelete, path)

	cluster := strings.Replace(timeoutConfig(name, "2s", true), "  timeouts {", "  tags = { team = \"ml\" }\n  timeouts {", 1)
	c.write(cluster)
	c.must("init", "-input=false")
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 {
		t.Fatalf("kept timeout exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "kept timeout", out, "The cluster is not active")
	uid := assertCreateOutcome(t, c, name, "creating", false)
	if c.heldUID(addr) != uid {
		t.Fatal("timeout lost the private UID")
	}

	// Seed both dependents with the saved tag value without resuming the cluster.
	const dependencies = `
resource "terraform_data" "control" {
  triggers_replace = "ml"
}
resource "terraform_data" "consumer" {
  triggers_replace = %s
}
`
	cluster = strings.Replace(cluster, `create = "2s"`, `create = "2m"`, 1)
	c.write(cluster + fmt.Sprintf(dependencies, `"ml"`))
	c.must("apply", "-target="+control, "-target="+consumer, "-auto-approve")
	assertClusterInstance(t, c, uid, "creating", false)
	ids := map[string]string{
		control:  c.cliInstance(control).Attributes.ID,
		consumer: c.cliInstance(consumer).Attributes.ID,
	}

	c.write(cluster + fmt.Sprintf(dependencies, addr+".tags_all.team"))
	c.must("plan", "-out=resume.tfplan")
	plan, err := c.command("show", "-json", "resume.tfplan").Output()
	if err != nil {
		t.Fatalf("couldn't read the saved resume plan: %v", err)
	}
	changes := map[string]*tfjson.Change{}
	for _, r := range parsePlan(t, string(plan)).ResourceChanges {
		changes[r.Address] = r.Change
	}
	wait := changes[addr]
	if wait == nil || !wait.Actions.Update() || len(wait.ReplacePaths) != 0 {
		t.Fatalf("expected an in-place cluster wait, got %+v", wait)
	}
	for a, id := range ids {
		change := changes[a]
		if change == nil || !change.Actions.NoOp() || len(change.ReplacePaths) != 0 {
			t.Fatalf("expected %s to keep its ID and trigger during the wait, got %+v", a, change)
		}
		before := savedResumePlanObject(t, a+" before", change.Before)
		after := savedResumePlanObject(t, a+" after", change.After)
		if id == "" || before["id"] != id || after["id"] != id || before["triggers_replace"] != "ml" || after["triggers_replace"] != "ml" {
			t.Fatalf("%s lost its seeded ID or team tag in the saved plan", a)
		}
	}
	before := savedResumePlanObject(t, addr+" before", wait.Before)
	after := savedResumePlanObject(t, addr+" after", wait.After)
	unknown := savedResumePlanObject(t, addr+" after_unknown", wait.AfterUnknown)
	priorTags := savedResumePlanObject(t, addr+" prior tags_all", before["tags_all"])
	plannedTags := savedResumePlanObject(t, addr+" planned tags_all", after["tags_all"])
	if before["state"] != "creating" || before["uid"] != uid || unknown["state"] != true {
		t.Fatal("expected a wait on the kept cluster with readiness still unknown")
	}
	if priorTags["team"] != "ml" || plannedTags["team"] != "ml" {
		t.Fatal("the wait plan lost the known team tag")
	}

	c.must("apply", "resume.tfplan")
	assertClusterInstance(t, c, uid, "active", false)
	if c.heldUID(addr) != uid || fakeUID(t, path) != uid {
		t.Fatal("resume changed the cluster identity")
	}
	for a, id := range ids {
		if got := c.cliInstance(a).Attributes.ID; got != id {
			t.Fatalf("%s was replaced during resume: ID %q, want %q", a, got, id)
		}
	}
	c.must("plan", "-detailed-exitcode")
	creates(1)
	patches(0)
	deletes(0)

	c.must("destroy", "-auto-approve")
	deletes(1)
	requireNoManagedState(t, c)
	if status, _, err := readFakeStore(path); err != nil || status != http.StatusNotFound {
		t.Fatalf("the cluster remained after destroy: status %d, %v", status, err)
	}
}

func savedResumePlanObject(t *testing.T, field string, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected %s to be a saved plan object, got %T", field, value)
	}
	return object
}
