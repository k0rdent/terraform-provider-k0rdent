//go:build unix

package acceptance

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A stopped v0.1.0 rules update can leave the same evidence as replacing the
// group. The UID is still on the platform, but there is no old UID to compare.
func TestAccLegacySecurityGroup_InterruptedRulesUpdate(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it changes the group outside Terraform while keeping its UID")
	const name = "uid-interrupted-rules-update"
	object := scopedAPIPath("/networking/security-groups")(name)
	c := newCLIRun(t)
	config := securityGroupConfig(name, false)
	c.write(config)
	c.must("apply", "-auto-approve")
	t.Cleanup(func() { removeInterruptedReplacementFromFake(t, object) })
	original := fakeUID(t, object)
	firstReleaseToken(t, object)
	firstReleaseRow(t, c, securityGroupAddr)
	if c.heldUID(securityGroupAddr) != "" {
		t.Fatal("the row has a UID to compare")
	}
	changeLegacyGroupRules(t, object)
	if got := fakeUID(t, object); got != original {
		t.Fatalf("the rules update changed the UID to %q, want %q", got, original)
	}

	c.write(strings.Replace(config, `destination_port_range = "22"`, `destination_port_range = "2222"`, 1))
	mustSay(t, "plan", c.must("plan", "-out=update.tfplan"), couldNotRecover, "ingress or egress rules differ")
	patches := countRequests(t, http.MethodPatch, object)
	out, code := c.runCode("apply", "update.tfplan")
	if code != 1 {
		t.Fatalf("apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply", out, couldNotRecover, "ingress or egress rules differ")
	patches(0)
	c.must("plan", "-destroy")

	c.must("state", "rm", securityGroupAddr)
	c.must("import", securityGroupAddr, accRegion+"/"+accProject+"/"+name)
	if got := c.heldUID(securityGroupAddr); got != original {
		t.Fatalf("import recorded UID %q, want %q", got, original)
	}
	mustSay(t, "plan after import", c.must("plan"), "No changes")
	c.must("destroy", "-auto-approve")
	awaitFakeGone(t, object)
}

func changeLegacyGroupRules(t *testing.T, object string) {
	t.Helper()
	_, body, err := readFake(object)
	var group struct {
		Rules json.RawMessage `json:"rules"`
	}
	if err != nil || json.Unmarshal(body, &group) != nil || !strings.Contains(string(group.Rules), `"destinationPortRange":"22"`) {
		t.Fatalf("could not read original rules: %s %v", body, err)
	}
	rules := strings.Replace(string(group.Rules), `"destinationPortRange":"22"`, `"destinationPortRange":"2222"`, 1)
	if err := patchFake(object, `{"rules":`+rules+`}`); err != nil {
		t.Fatal(err)
	}
	awaitSettled(t, object)
}
