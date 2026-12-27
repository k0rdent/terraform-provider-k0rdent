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
		if !tc.adoptsExisting {
			continue
		}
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
	tc = applyReplacementParent(tc, c, "split-replacement-"+mode)
	marker := "acc-derived-split-" + tc.name + "-" + mode
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	base := tc.parent + generatedCreateConfig(tc.resource, marker, fields, true)
	dep := func(cmd string) string {
		return "\nresource \"terraform_data\" \"dep\" {\n  input = " + tc.resource + ".test.id\n" +
			"  provisioner \"local-exec\" {\n    command = \"" + cmd + "\"\n  }\n}\n"
	}
	c.write(base)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	if id == "" {
		id = admitted.id(t)
	}
	api := tc.collection + "/" + id
	uid := fakeUID(t, api)
	address := tc.resource + ".test"
	c.must("taint", address)

	c.write(base + dep("exit 1"))
	var out string
	var code int
	if mode == "saved-plan" {
		out, code = c.runCode("plan", "-refresh=false", "-out=r.tfplan", "-no-color")
		if code == 0 {
			out, code = c.runCode("apply", "-no-color", "r.tfplan")
		}
	} else {
		out, code = c.runCode("apply", "-auto-approve", "-refresh=false", "-no-color")
	}
	if code != 1 || !strings.Contains(out, "local-exec provisioner error") {
		t.Fatalf("adopting apply should stop at the dependent, got exit %d:\n%s", code, out)
	}
	state := c.must("state", "pull")
	if !strings.Contains(state, `"deposed":`) {
		t.Fatal("adopting apply did not leave a deposed copy")
	}

	c.write(base + dep("true"))
	out, code = c.runCode("apply", "-auto-approve", "-no-color")
	if code != 0 {
		t.Fatalf("cleanup apply exited %d:\n%s", code, out)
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
	mustSay(t, "deposed cleanup warning", out, "Another address now holds")
	if strings.Contains(c.must("state", "pull"), `"deposed":`) {
		t.Fatal("cleanup left the deposed copy in state")
	}
	c.must("destroy", "-auto-approve", "-no-color")
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Fatalf("genuine destroy left %s reading HTTP %d, %v", api, status, err)
	}
}

func TestAccGeneratedCreate_DeletesObjectsWithoutAReceipt(t *testing.T) {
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
