package acceptance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestAccResume_FileStoreUnknownDescription(t *testing.T) {
	t.Parallel()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}

	const name = "acc-resume-unknown-edit"
	const description = "resolved during recovery"
	const saved = "resume.tfplan"
	store := fileStoreType + ".test"
	link := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/" + name
	c := newCLIRun(t)
	config := func(budget, expr string) string {
		hcl := fileStoreConfigWithConsumerArgs(name, createsSlowly, 1024, `  consumers   = {}
  description = `+expr)
		return addLifecycleTimeout(hcl, budget)
	}
	c.write(config(`"1s"`, `"original"`))
	c.destroyOnCleanup()
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || !strings.Contains(out, "The file store is still being created") {
		t.Fatalf("expected interrupted create, exit %d:\n%s", code, out)
	}
	held := c.cliInstance(store)
	uid := c.heldUID(store)
	if held.Status != "tainted" || held.Attributes.ID != name || held.Attributes.State != "creating" ||
		uid == "" || string(c.privateState(store)["create_unsettled"]) != "true" {
		t.Fatalf("expected a tainted, unfinished store with ownership evidence, got %+v", held)
	}
	c.must("untaint", store)

	// Creating the upstream resource makes its output unknown until apply.
	c.write(config(`"2m"`, "terraform_data.edit.output") + fmt.Sprintf(`
resource "terraform_data" "edit" {
  input = %q
}
`, description))
	c.must("plan", "-out="+saved)
	raw, err := c.command("show", "-json", saved).Output()
	if err != nil {
		t.Fatal(err)
	}
	var sawEdit, sawStore bool
	for _, rc := range parsePlan(t, string(raw)).ResourceChanges {
		if rc.Address != "terraform_data.edit" && rc.Address != store {
			continue
		}
		unknown := resumePlanObject(t, rc.Change.AfterUnknown)
		after := resumePlanObject(t, rc.Change.After)
		switch rc.Address {
		case "terraform_data.edit":
			sawEdit = true
			if !rc.Change.Actions.Create() || after["input"] != description || !anyUnknown(unknown["output"]) {
				t.Fatalf("expected a new upstream edit with unresolved output, got %+v", rc.Change)
			}
		case store:
			sawStore = true
			before := resumePlanObject(t, rc.Change.Before)
			if !rc.Change.Actions.Update() || before["state"] != "creating" || before["self_link"] != link ||
				before["description"] != "original" || !anyUnknown(unknown["description"]) {
				t.Fatalf("expected an unfinished store with an unresolved description edit, got %+v", rc.Change)
			}
			// Continue through apply to capture Core's final-plan diagnostic on the old provider.
			if !anyUnknown(unknown["self_link"]) {
				t.Errorf("saved plan promised self_link %v before the description resolved", after["self_link"])
			}
		}
	}
	if !sawEdit || !sawStore {
		t.Fatal("saved plan must contain both the upstream create and the store update")
	}

	applied, err := c.command("apply", "-no-color", saved).CombinedOutput()
	if err != nil {
		t.Fatalf("applying %s: %v\n%s", saved, err, applied)
	}
	if c.heldUID(store) != uid {
		t.Fatal("resume changed the file store UID")
	}
	// Inspect persisted values before a refresh can repair the state.
	var state tfjson.State
	if err := json.Unmarshal([]byte(c.must("show", "-json")), &state); err != nil {
		t.Fatal(err)
	}
	if state.Values == nil || state.Values.RootModule == nil {
		t.Fatal("missing root module after resume")
	}
	values := make(map[string]map[string]any)
	for _, r := range state.Values.RootModule.Resources {
		values[r.Address] = r.AttributeValues
	}
	got := values[store]
	if values["terraform_data.edit"]["output"] != description || got["description"] != description ||
		got["state"] != "active" || got["self_link"] != link {
		t.Errorf("upstream output = %v, resumed store = %v", values["terraform_data.edit"]["output"], got)
	}
	c.must("plan", "-detailed-exitcode")
}

func resumePlanObject(t *testing.T, value any) map[string]any {
	t.Helper()
	object, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("expected a saved plan object, got %T", value)
	}
	return object
}
