//go:build unix

package acceptance

import (
	"net/http"
	"slices"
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

	if tc.parent == "" {
		defer recorder.pairReads(t, api)()
	}
	out, code := c.runCode("apply", "-auto-approve", "-no-color")
	if code != 0 {
		t.Fatalf("cleanup apply exited %d:\n%s", code, out)
	}
	deletes := 0
	for _, r := range recorder.snapshot() {
		if r.method == http.MethodDelete && r.path == api {
			deletes++
		}
	}
	if tc.parent != "" {
		checkUnseenRow(t, c, address, api, uid, out, deletes)
		return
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

// checkUnseenRow tests a deletion risk during recovery. While the current row
// waits for its parent, Terraform can refresh the deposed copy and plan its
// deletion. The plan warns, but apply deletes the object. The current row
// remains, so the next plan detects the loss and the next apply recreates the
// object.
func checkUnseenRow(t *testing.T, c *cliRun, address, api, uid, out string, deletes int) {
	t.Helper()
	mustSay(t, "the plan that can't keep the object", out, "This plan can delete an object that another row keeps", uid, "terraform state rm")
	if deletes != 1 {
		t.Fatalf("cleanup sent %d DELETEs, want 1", deletes)
	}
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Fatalf("right after the cleanup %s reads HTTP %d, %v, want it gone", api, status, err)
	}
	if rows := c.rowsAt(address); !slices.Equal(rows, []heldRow{{uid: uid}}) {
		t.Fatalf("right after the cleanup state holds %+v, want the current row of %s alone", rows, uid)
	}
	c.must("apply", "-auto-approve", "-no-color")
	if got := fakeUID(t, api); got == uid {
		t.Fatalf("the platform still has %s, which the cleanup deleted", uid)
	}
	c.holds(address, api)
	c.must("plan", "-detailed-exitcode", "-no-color")
	c.must("destroy", "-auto-approve", "-no-color")
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Fatalf("genuine destroy left %s reading HTTP %d, %v", api, status, err)
	}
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
