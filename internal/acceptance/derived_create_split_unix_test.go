//go:build unix

package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

// The adopting apply stops before deposed cleanup (a dependent fails), so the
// deposed delete runs in the next apply, in a provider process that adopted nothing.
func TestAccGeneratedCreate_KeepsTheAdoptedObjectAcrossApplies(t *testing.T) {
	fakeOnly(t, "it checks that deposed cleanup sends no delete to the adopted object")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []string{"apply", "saved-plan"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkSplitDeposed(t, tc, mode, "")
			})
		}
	}
}

func checkSplitDeposed(t *testing.T, tc generatedCreateCase, mode, id string) {
	t.Helper()
	c := newCLIRun(t)
	from := "derived"
	if id != "" {
		from = "explicit"
	}
	tc = applyReplacementParent(tc, c, "split-"+from+"-"+mode)
	marker := "acc-" + from + "-split-" + tc.name + "-" + mode
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	base := tc.parent + generatedCreateConfig(tc.resource, marker, fields, true)
	c.write(base)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	if id == "" {
		id = admitted.id(t)
	}
	api := tc.collection + "/" + id
	uid := fakeUID(t, api)
	address := tc.resource + ".test"
	leaveSplitDeposed(t, c, base, address, mode)

	var out string
	if tc.parent == "" {
		defer recorder.pairReads(t, api)()
		out = c.must("apply", "-auto-approve", "-no-color")
	} else {
		// The failed provisioner has left the deposed copy. Remove the fixture
		// so its tainted row doesn't require a replacement in the cleanup plan.
		c.must("state", "rm", "terraform_data.dep")
		c.write(base)
		out = applyDeposedCleanupPlan(c, address, uid)
	}
	deletes := 0
	for _, r := range recorder.snapshot() {
		if r.method == http.MethodDelete && r.path == api {
			deletes++
		}
	}
	status, _, err := readFake(api)
	if status != http.StatusOK || err != nil || deletes != 0 {
		t.Fatalf("cleanup of %s got HTTP %d, %v and sent %d DELETEs", id, status, err, deletes)
	}
	if got := fakeUID(t, api); got != uid {
		t.Fatalf("cleanup changed UID from %q to %q", uid, got)
	}
	mustSay(t, "state after deposed cleanup", c.must("state", "show", "-no-color", address), id)
	mustSay(t, "deposed cleanup warning", out, "This run's replacement, or another address, now holds")
	if strings.Contains(c.must("state", "pull"), `"deposed":`) {
		t.Fatal("cleanup left the deposed copy in state")
	}
	c.must("destroy", "-auto-approve", "-no-color")
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Fatalf("genuine destroy left %s reading HTTP %d, %v", api, status, err)
	}
}

// applyDeposedCleanupPlan follows the warning for the order in which the plan
// saw the two copies. Applying the saved file keeps that decision.
func applyDeposedCleanupPlan(c *cliRun, address, uid string) string {
	c.t.Helper()
	const file = "cleanup.tfplan"
	const (
		dropsOlder = "This plan drops the older of two addresses for one object"
		twoMarks   = "This plan can delete an object with two takeover marks"
	)
	plan := c.must("plan", "-no-color", "-out="+file)
	requireUpdate := true
	switch {
	case strings.Contains(plan, olderRowWarning):
		mustSay(c.t, "the cleanup plan", plan, olderRowWarning, uid,
			"If this plan destroys a deposed object", "updates the same address in place, apply it",
			"first check that the plan replaces nothing else")
		c.t.Log(olderRowWarning)
	case strings.Contains(plan, dropsOlder):
		requireUpdate = false
		mustSay(c.t, "the cleanup plan", plan, dropsOlder, uid,
			"If that's a deposed object, which is the old copy of a stopped replacement, apply as usual. The object stays.")
		c.t.Log(dropsOlder)
	case strings.Contains(plan, twoMarks):
		mustSay(c.t, "the cleanup plan", plan, twoMarks, uid,
			"If this plan destroys a deposed copy of this same address after a stopped replacement, leave the state alone and apply again.")
		c.t.Log(twoMarks)
	default:
		c.t.Fatalf("the cleanup plan gave no recognized warning:\n%s", plan)
	}
	if c.t.Failed() {
		c.t.FailNow()
	}
	checkDeposedCleanupPlan(c, address, file, requireUpdate)
	return c.must("apply", "-no-color", file)
}

func checkDeposedCleanupPlan(c *cliRun, address, file string, requireUpdate bool) {
	c.t.Helper()
	plan := parsePlan(c.t, c.must("show", "-json", file))
	deletes, updates := 0, 0
	for _, change := range plan.ResourceChanges {
		actions := change.Change.Actions
		switch {
		case actions.Replace():
			c.t.Fatalf("the cleanup plan replaces %s", change.Address)
		case actions.Delete():
			if change.Address != address || change.DeposedKey == "" {
				c.t.Fatalf("the cleanup plan deletes %s with deposed key %q, want only the old copy of %s",
					change.Address, change.DeposedKey, address)
			}
			deletes++
		case actions.Update() && change.Address == address && change.DeposedKey == "":
			updates++
		}
	}
	if deletes != 1 || requireUpdate && updates != 1 {
		c.t.Fatalf("the cleanup plan has %d deposed deletes and %d in-place updates of %s (update required: %t)",
			deletes, updates, address, requireUpdate)
	}
}

func leaveSplitDeposed(t *testing.T, c *cliRun, base, address, mode string, flags ...string) {
	t.Helper()
	dep := func(cmd string) string {
		return "\nresource \"terraform_data\" \"dep\" {\n  input = " + address + ".id\n" +
			"  provisioner \"local-exec\" {\n    command = \"" + cmd + "\"\n  }\n}\n"
	}
	c.must("taint", address)
	c.write(base + dep("exit 1"))
	var out string
	var code int
	if mode == "saved-plan" {
		out, code = c.runCode(append([]string{"plan", "-refresh=false", "-out=r.tfplan", "-no-color"}, flags...)...)
		if code == 0 {
			args := append([]string{"apply", "-no-color"}, flags...)
			out, code = c.runCode(append(args, "r.tfplan")...)
		}
	} else {
		out, code = c.runCode(append([]string{"apply", "-auto-approve", "-refresh=false", "-no-color"}, flags...)...)
	}
	if code != 1 || !strings.Contains(out, "local-exec provisioner error") {
		t.Fatalf("adopting apply should stop at the dependent, got exit %d:\n%s", code, out)
	}
	if state := c.must("state", "pull"); !strings.Contains(state, `"deposed":`) {
		t.Fatal("adopting apply did not leave a deposed copy")
	}
	c.write(base + dep("true"))
}

func TestAccGeneratedCreate_DeletesObjectsWithoutAToken(t *testing.T) {
	fakeOnly(t, "it verifies legacy objects can still be deleted")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.resource != networkType && tc.resource != securityGroupType {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLIRun(t)
			id := "tf-legacy-receipt-" + tc.name
			c.write(generatedCreateConfig(tc.resource, id, "  id = \""+id+"\"\n"+tc.fields, false))
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			c.must("destroy", "-auto-approve")
			if status, _, err := readFake(tc.collection + "/" + id); status != http.StatusNotFound || err != nil {
				t.Fatalf("legacy destroy left %s reading HTTP %d, %v", id, status, err)
			}
		})
	}
}
