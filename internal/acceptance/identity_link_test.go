package acceptance

import (
	"fmt"
	"strings"
	"testing"
)

func TestAccFileStore_ReplacementLink(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}
	const name = "acc-id-link-original"
	const replacement = "acc-id-link-new"
	c := newCLIRun(t)
	config := func(expr string) string {
		base := fileStoreConfigWithConsumerArgs(name, "storage", 1024, `  consumers     = {}
  allow_replace = true`)
		return strings.Replace(base, fmt.Sprintf("%q", name), expr, 1)
	}
	c.write(config(fmt.Sprintf("%q", name)))
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	link := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/" + name
	deletes := countRequests(t, "DELETE", link)
	for _, tc := range []struct{ kind, expr string }{
		{"unchanged", fmt.Sprintf("%q", name)},
		{"different", fmt.Sprintf("%q", replacement)},
		{"unresolved", "terraform_data.selector.output"},
	} {
		hcl := config(tc.expr) + fmt.Sprintf("\nresource \"terraform_data\" \"selector\" { input = %q }\n", replacement)
		c.write(hcl)
		file := tc.kind + ".tfplan"
		c.must("plan", "-out="+file)
		raw, err := c.command("show", "-json", file).Output()
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, rc := range parsePlan(t, string(raw)).ResourceChanges {
			if rc.Address != fileStoreAddr {
				continue
			}
			seen = true
			change := rc.Change
			if resumePlanObject(t, change.Before)["self_link"] != link {
				t.Fatal("unexpected original link")
			}
			after := resumePlanObject(t, change.After)
			unknown := resumePlanObject(t, change.AfterUnknown)
			switch tc.kind {
			case "unchanged":
				if !change.Actions.NoOp() || after["id"] != name || after["self_link"] != link {
					t.Error("unchanged store lost its identity")
				}
			case "different":
				if !change.Actions.Replace() || after["id"] != replacement || !anyUnknown(unknown["self_link"]) {
					t.Error("replacement needs the new ID and an unknown link")
				}
			case "unresolved":
				if !change.Actions.Replace() || !anyUnknown(unknown["id"]) || !anyUnknown(unknown["self_link"]) {
					t.Error("replacement with an unresolved ID needs an unknown ID and link")
				}
			}
		}
		if !seen {
			t.Fatal("store missing from plan")
		}
	}
	deletes(0)
}
