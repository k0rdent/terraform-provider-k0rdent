package acceptance

import (
	"encoding/json"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestAccFileStore_ReplacementNeedsCurrentPermission(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}
	const name = "acc-store-current-permission"
	store := fileStoreType + ".test"
	c := newCLIRun(t)
	config := fileStoreConfigWithConsumerArgs(name, "Current permission", 1024, `  consumers     = {}
  allow_replace = true`)
	c.write(config)
	c.must("apply", "-auto-approve")
	c.destroyOnCleanup()
	var state tfjson.State
	if err := json.Unmarshal([]byte(c.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	if state.Values == nil || state.Values.RootModule == nil {
		t.Fatal("missing state")
	}
	resources := state.Values.RootModule.Resources
	if len(resources) != 1 || resources[0].Address != store || resources[0].AttributeValues["allow_replace"] != true {
		t.Fatal("missing prior permission")
	}

	edit := strings.Replace(config, `share_type   = "general"`, `share_type   = "high-speed"`, 1) + `
resource "terraform_data" "permission" { input = true }
`
	c.write(strings.Replace(edit, "allow_replace = true", "allow_replace = terraform_data.permission.output", 1))
	out, code := c.runCode("plan", "-refresh=false")
	if code != 1 || !strings.Contains(out, "Changing `share_type` would replace this file store") {
		t.Fatalf("expected a refusal despite prior permission, exit %d:\n%s", code, out)
	}

	c.write(edit)
	c.must("plan", "-refresh=false", "-out=allowed.tfplan")
	var plan tfjson.Plan
	if err := json.Unmarshal([]byte(c.must("show", "-json", "allowed.tfplan")), &plan); err != nil {
		t.Fatal(err)
	}
	for _, rc := range plan.ResourceChanges {
		if rc.Address == store && rc.Change != nil && rc.Change.Actions.Replace() {
			return
		}
	}
	t.Fatal("literal permission did not plan a replacement")
}
