package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// A minimal rule for tests that only need a group to exist.
const denyIngress = `  ingress {
    action             = "deny"
    protocol           = "any"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }`

func TestAccSecurity_UnrestrictedRuleWarning(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	c := newCLIRun(t)
	const broad = `
  egress {
    action             = "permit"
    protocol           = "any"
    source_prefix      = "0.0.0.0/0"
    destination_prefix = "0.0.0.0/0"
  }
`
	ingress := strings.Replace(broad, "egress", "ingress", 1)
	warning := regexp.MustCompile("(?im)^Warning: .*unrestricted")
	for _, tc := range []struct {
		name, rules string
		want        int
	}{
		{"outbound", broad, 1},
		{"inbound", ingress, 1},
		{"both", ingress + broad, 1},
		{"deny", strings.Replace(broad, "permit", "deny", 1), 0},
		{"restricted", strings.Replace(ingress, "0.0.0.0/0", "192.0.2.0/24", 1), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c.write(fmt.Sprintf("resource %q \"test\" {\n%s}\n", securityGroupType, tc.rules))
			out := c.must("plan")
			if got := len(warning.FindAllString(out, -1)); got != tc.want {
				t.Errorf("got %d unrestricted warnings, want %d:\n%s", got, tc.want, out)
			}
		})
	}
}

func TestAccSecurity_EmptyRules(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		skipTest(t, "the CLI sequence runs on unix")
	}
	c := newCLIRun(t)
	const id = "acc-last-rule"
	empty := fmt.Sprintf("resource %q \"test\" { id = %q }\n", securityGroupType, id)
	root := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/" + id
	c.write(empty)
	c.destroyOnCleanup()

	c.must("apply", "-auto-approve")
	checkSecurityGroupRuleCount(t, root, 0)

	c.write(dynamicIngressConfig(id, "tcp", "443"))
	c.must("apply", "-auto-approve")
	checkSecurityGroupRuleCount(t, root, 1)

	c.write(empty)
	c.must("apply", "-auto-approve")
	checkSecurityGroupRuleCount(t, root, 0)

	c.write(dynamicIngressConfig(id, "tcp", "443"))
	c.must("apply", "-auto-approve")
	c.write(empty)
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

func checkSecurityGroupRuleCount(t *testing.T, path string, wantIngress int) {
	t.Helper()
	status, body, err := readFakeStore(path)
	if err != nil || status != http.StatusOK {
		t.Fatalf("read security group: HTTP %d, %v", status, err)
	}
	var group struct {
		Rules struct {
			Ingress []json.RawMessage
			Egress  []json.RawMessage
		}
	}
	if err := json.Unmarshal(body, &group); err != nil {
		t.Fatal(err)
	}
	if ingress, egress := len(group.Rules.Ingress), len(group.Rules.Egress); ingress != wantIngress || egress != 0 {
		t.Fatalf("stored rule counts = %d ingress and %d egress, want %d ingress and no egress", ingress, egress, wantIngress)
	}

}

// A group that already has no rules still needs a working destroy path.
func TestAccSecurity_DestroyImportedEmptyGroup(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const id = "acc-empty-legacy"
	c := newCLIRun(t)
	c.write(fmt.Sprintf("resource %q \"test\" { id = %q }\n", securityGroupType, id))
	root := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups"
	if err := postFake(root, fmt.Sprintf(`{"id":%q,"rules":{"ingress":[],"egress":[]}}`, id)); err != nil {
		t.Fatal(err)
	}
	c.must("import", securityGroupAddr, id)
	c.must("destroy", "-auto-approve")
	if n, err := fakeServed("DELETE", root+"/"+id); err != nil || n != 1 {
		t.Fatalf("expected one delete, got %d: %v", n, err)
	}
}

// Terraform deletes a tainted group with only the attributes in its row, so an
// import has to record the digest of the group's create token there.
func TestAccSecurity_GroupImportRecordsTheCreateReceipt(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	const id = "acc-import-receipt"
	config := fmt.Sprintf("resource %q \"test\" {\n  id           = %q\n  create_token = \"import-receipt\"\n%s\n}\n",
		securityGroupType, id, denyIngress)
	c := newCLIRun(t)
	c.write(config)
	c.must("apply", "-auto-approve")
	made := c.cliInstance(securityGroupAddr).Attributes
	if made.ReceiptDigest == "" {
		t.Fatal("the create recorded no receipt digest")
	}
	c.must("state", "rm", securityGroupAddr)
	c.write(adopt(config, securityGroupType, accRegion+"/"+accProject+"/"+id))
	c.must("apply", "-auto-approve")
	if held := c.cliInstance(securityGroupAddr).Attributes; held.ReceiptDigest != made.ReceiptDigest || held.UID != made.UID {
		t.Fatalf("the import recorded digest %q and UID %q, want %q and %q", held.ReceiptDigest, held.UID, made.ReceiptDigest, made.UID)
	}
	c.must("plan", "-detailed-exitcode")
	c.must("taint", securityGroupAddr)
	c.must("destroy", "-auto-approve", "-refresh=false")
	api := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/security-groups/" + id
	if n, err := fakeServed("DELETE", api); err != nil || n != 1 {
		t.Fatalf("expected one delete, got %d: %v", n, err)
	}
}
