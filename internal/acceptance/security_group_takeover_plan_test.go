package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

const emptyGroupWarning = "Security group has no rules"

func TestAccSecurity_TaintedTakeoverWarnsAboutIngressWithUnknownEgress(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it inspects the group after applying the saved takeover plan")
	const id = "acc-tainted-unknown-egress"
	c := newCLIRun(t)
	groupStart := fmt.Sprintf(`
resource "terraform_data" "rules" {
  input = ["0.0.0.0/0"]
}
resource %q "test" {
  id = %q
  create_token = %q
%s`, securityGroupType, id, id, replacesLast)
	const groupEnd = `
  dynamic "egress" {
    for_each = terraform_data.rules.output
    content {
      action             = "permit"
      protocol           = "any"
      source_prefix      = "0.0.0.0/0"
      destination_prefix = egress.value
    }
  }
}
`
	c.write(groupStart + `
  ingress {
    name                   = "allow-ssh"
    action                 = "permit"
    protocol               = "tcp"
    source_prefix          = "203.0.113.0/24"
    destination_prefix     = "0.0.0.0/0"
    destination_port_range = "22"
  }
` + groupEnd)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	object := projectAPIPath("/networking/security-groups/" + id)
	uid := fakeUID(t, object)
	c.must("taint", securityGroupAddr)
	c.write(groupStart + groupEnd)

	out := c.must("plan", "-replace=terraform_data.rules", "-out=takeover.tfplan")
	plan := parsePlan(t, c.must("show", "-json", "takeover.tfplan"))
	var replacesGroup bool
	for _, change := range plan.ResourceChanges {
		if change.Address == securityGroupAddr {
			unknown, ok := change.Change.AfterUnknown.(map[string]any)
			replacesGroup = ok && change.Change.Actions.CreateBeforeDestroy() && unknown["egress"] == true
			break
		}
	}
	if !replacesGroup {
		t.Fatalf("expected create before destroy with unknown egress:\n%s", out)
	}
	mustSay(t, "tainted takeover plan", out, "The takeover keeps the security group's ingress rules")
	c.must("apply", "takeover.tfplan")
	if got := fakeUID(t, object); got != uid {
		t.Errorf("takeover UID is %q, want %q", got, uid)
	}
	rules := readTakeoverPlanRules(t, object)
	if len(rules.Ingress) != 1 || rules.Ingress[0].Name != "allow-ssh" {
		t.Errorf("ingress after takeover = %+v, want allow-ssh", rules.Ingress)
	}
}

func TestAccSecurity_DestinationReplacementWarnsAboutEmptyRules(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it inspects the group after applying the saved replacement plan")
	const old, next = "acc-rules-source", "acc-rules-destination"
	c := newCLIRun(t)
	destination := inLast(securityGroupConfig(next, false), fmt.Sprintf("  create_token = %q\n  depends_on = [%s]\n", next, securityGroupAddr))
	destination = strings.Replace(destination, `"test" {`, `"destination" {`, 1)
	c.write(securityGroupConfig(old, false) + destination)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	object := projectAPIPath("/networking/security-groups/" + next)
	uid := fakeUID(t, object)
	if rules := readTakeoverPlanRules(t, object); len(rules.Ingress) != 1 || len(rules.Egress) != 1 {
		t.Fatalf("expected one live rule in each direction, got %+v", rules)
	}

	c.write(emptyTakeoverPlanGroup(next))
	out := c.must("plan", "-out=replacement.tfplan")
	mustSay(t, "destination replacement plan", out, emptyGroupWarning, "The platform can report a group with no rules as failed.")
	mustNotSay(t, "destination replacement plan", out, "The takeover keeps the security group's ingress rules", "The takeover keeps the security group's egress rules")
	assertDestinationReplacement(t, c, "replacement.tfplan", securityGroupType)
	c.must("apply", "-parallelism=1", "replacement.tfplan")
	awaitFakeGone(t, projectAPIPath("/networking/security-groups/"+old))
	assertEmptyGroupReplacement(t, object, uid)
}

func TestAccSecurity_TaintedDestroyFirstWithoutRefreshWarnsAboutEmptyRules(t *testing.T) {
	t.Parallel()
	fakeOnly(t, "it inspects the group after applying the saved replacement plan")
	const id = "acc-tainted-rules-no-refresh"
	c := newCLIRun(t)
	c.write(inLast(securityGroupConfig(id, false), fmt.Sprintf("  create_token = %q\n", id)))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	object := projectAPIPath("/networking/security-groups/" + id)
	uid := fakeUID(t, object)
	c.must("taint", securityGroupAddr)
	c.write(emptyTakeoverPlanGroup(id))

	out := c.must("plan", "-refresh=false", "-out=replacement.tfplan")
	mustSay(t, "tainted replacement plan without refresh", out, emptyGroupWarning, "The platform can report a group with no rules as failed.")
	plan := parsePlan(t, c.must("show", "-json", "replacement.tfplan"))
	if changes := plan.ResourceChanges; len(changes) != 1 || changes[0].Address != securityGroupAddr || !changes[0].Change.Actions.DestroyBeforeCreate() {
		t.Fatalf("expected destroy before create of %s:\n%s", securityGroupAddr, out)
	}
	c.must("apply", "replacement.tfplan")
	assertEmptyGroupReplacement(t, object, uid)
}

func emptyTakeoverPlanGroup(id string) string {
	return fmt.Sprintf("resource %q \"test\" {\n  id = %q\n  create_token = %q\n}\n", securityGroupType, id, id)
}

func assertDestinationReplacement(t *testing.T, c *cliRun, filename, resourceType string) {
	t.Helper()
	plan := parsePlan(t, c.must("show", "-json", filename))
	var replacesSource, deletesDestination bool
	for _, change := range plan.ResourceChanges {
		switch change.Address {
		case resourceType + ".test":
			replacesSource = change.Change.Actions.DestroyBeforeCreate()
		case resourceType + ".destination":
			deletesDestination = change.Change.Actions.Delete()
		}
	}
	if !replacesSource || !deletesDestination {
		t.Errorf("expected destroy before create at %s.test and deletion at %s.destination", resourceType, resourceType)
	}
}

type takeoverPlanRules struct {
	Ingress []struct{ Name string }
	Egress  []json.RawMessage
}

func readTakeoverPlanRules(t *testing.T, object string) takeoverPlanRules {
	t.Helper()
	status, body, err := readFake(object)
	var group struct{ Rules takeoverPlanRules }
	if err != nil || status != http.StatusOK || json.Unmarshal(body, &group) != nil {
		t.Fatalf("read %s: status %d, error %v, body %s", object, status, err, body)
	}
	return group.Rules
}

func assertEmptyGroupReplacement(t *testing.T, object, oldUID string) {
	t.Helper()
	if got := fakeUID(t, object); got == oldUID {
		t.Errorf("replacement retained UID %q", oldUID)
	}
	if rules := readTakeoverPlanRules(t, object); len(rules.Ingress) != 0 || len(rules.Egress) != 0 {
		t.Errorf("replacement has rules: %+v", rules)
	}
}
