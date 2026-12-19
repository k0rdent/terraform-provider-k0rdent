package acceptance

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	tfjson "github.com/hashicorp/terraform-json"
)

func TestAccResume_UnknownTimeoutKeepsLink(t *testing.T) {
	t.Parallel()
	checkResumeUnknownSetting(t, "acc-resume-unknown-timeout", "timeouts.create")
}

func TestAccResume_UnknownAllowReplaceKeepsLink(t *testing.T) {
	t.Parallel()
	checkResumeUnknownSetting(t, "acc-resume-unknown-allow", "allow_replace")
}

func checkResumeUnknownSetting(t *testing.T, name, setting string) {
	t.Helper()
	fakeOnly(t, countsServed)
	if realAPI {
		t.Fatal("local fake required")
	}

	const consumer = "terraform_data.consumer"
	const upstream = "terraform_data.setting"
	literal, want := `"2m"`, any("2m")
	if setting == "allow_replace" {
		literal, want = "false", false
	}
	store := fileStoreType + ".test"
	link := "/v1/regions/" + accRegion + "/projects/" + accProject + "/storage/file-stores/" + name
	c := newCLIRun(t)
	config := func(timeout, permission, trigger string) string {
		consumerArgs := "  consumers = {}"
		if permission != "" {
			consumerArgs = `  consumers     = {}
  allow_replace = ` + permission
		}
		hcl := fileStoreConfigWithConsumerArgs(name, createsSlowly, 1024, consumerArgs)
		hcl = addLifecycleTimeout(hcl, timeout)
		return hcl + fmt.Sprintf(`
resource "terraform_data" "consumer" { triggers_replace = %s }
`, trigger)
	}
	c.write(config(`"1s"`, "", fmt.Sprintf("%q", link)))
	c.must("apply", "-auto-approve", "-target="+consumer)
	c.destroyOnCleanup()
	id := c.cliInstance(consumer).Attributes.ID
	if id == "" {
		t.Fatal("seeded consumer has no ID")
	}
	out, code := c.runCode("apply", "-auto-approve")
	if code != 1 || !strings.Contains(out, "The file store is still being created") {
		t.Fatalf("expected interrupted create, exit %d:\n%s", code, out)
	}
	held := c.cliInstance(store)
	uid := c.heldUID(store)
	if held.Status != "tainted" || held.Attributes.State != "creating" || uid == "" ||
		string(c.privateState(store)["create_unsettled"]) != "true" {
		t.Fatalf("expected an interrupted create with ownership evidence, got %+v", held)
	}
	c.must("untaint", store)

	// Both plans create the same upstream resource. Only the source of
	// the setting changes between the literal and the reference.
	resumeConfig := func(expr string) string {
		timeout, permission := expr, ""
		if setting == "allow_replace" {
			timeout, permission = `"2m"`, expr
		}
		return config(timeout, permission, store+".self_link") + fmt.Sprintf(`
resource "terraform_data" "setting" { input = %s }
`, literal)
	}
	save := func(file, expr string, unresolved bool) {
		t.Helper()
		c.write(resumeConfig(expr))
		c.must("plan", "-out="+file)
		raw, err := c.command("show", "-json", file).Output()
		if err != nil {
			t.Fatal(err)
		}
		seen := make(map[string]bool)
		for _, rc := range parsePlan(t, string(raw)).ResourceChanges {
			change := rc.Change
			switch rc.Address {
			case upstream:
				after := resumePlanObject(t, change.After)
				unknown := resumePlanObject(t, change.AfterUnknown)
				if !change.Actions.Create() || after["input"] != want || !anyUnknown(unknown["output"]) {
					t.Fatalf("%s: expected a new setting with unknown output, got %+v", file, change)
				}
			case store:
				before := resumePlanObject(t, change.Before)
				after := resumePlanObject(t, change.After)
				unknown := resumePlanObject(t, change.AfterUnknown)
				if !change.Actions.Update() || before["state"] != "creating" || before["self_link"] != link {
					t.Fatalf("%s: expected in-place recovery of the original store, got %+v", file, change)
				}
				if setting == "allow_replace" {
					if anyUnknown(unknown["allow_replace"]) != unresolved || (!unresolved && after["allow_replace"] != false) {
						t.Fatalf("%s: allow_replace=%v, unknown=%v", file, after["allow_replace"], unknown["allow_replace"])
					}
				} else if unresolved {
					if !anyUnknown(resumePlanObject(t, unknown["timeouts"])["create"]) {
						t.Fatalf("%s: timeouts.create already resolved", file)
					}
				}
				if setting == "allow_replace" || !unresolved {
					if resumePlanObject(t, after["timeouts"])["create"] != "2m" {
						t.Fatalf("%s: expected a known 2m timeout", file)
					}
				}
				if anyUnknown(unknown["self_link"]) || after["self_link"] != link {
					t.Errorf("%s: lost the refreshed self_link, after=%v unknown=%v", file, after["self_link"], unknown["self_link"])
				}
			case consumer:
				before := resumePlanObject(t, change.Before)
				if before["id"] != id || before["triggers_replace"] != link {
					t.Fatalf("%s: consumer baseline changed: %v", file, before)
				}
				t.Logf("%s: consumer actions=%v", file, change.Actions)
				if !change.Actions.NoOp() || resumePlanObject(t, change.After)["triggers_replace"] != link {
					t.Errorf("%s: expected unchanged consumer, got %+v", file, change)
				}
			default:
				continue
			}
			seen[rc.Address] = true
		}
		if !seen[upstream] || !seen[store] || !seen[consumer] {
			t.Fatalf("%s: incomplete plan, saw %v", file, seen)
		}
	}
	patches := countRequests(t, "PATCH", link)
	deletes := countRequests(t, "DELETE", link)
	save("literal.tfplan", literal, false)
	save("resume.tfplan", upstream+".output", true)
	if setting == "allow_replace" {
		checkResumeReplacementRefused(t, c, resumeConfig(upstream+".output"))
	}

	// Continue after plan findings to distinguish a planned replacement
	// from a changed consumer ID and capture any final-plan error.
	applied, err := c.command("apply", "-no-color", "resume.tfplan").CombinedOutput()
	if err != nil {
		t.Fatalf("applying resume.tfplan: %v\n%s", err, applied)
	}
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
	if values[upstream]["output"] != want || resumePlanObject(t, got["timeouts"])["create"] != "2m" ||
		got["state"] != "active" || got["self_link"] != link || c.heldUID(store) != uid {
		t.Errorf("setting output = %v, resumed store = %v", values[upstream]["output"], got)
	}
	if setting == "allow_replace" && got["allow_replace"] != false {
		t.Errorf("persisted allow_replace = %v, want false", got["allow_replace"])
	}
	if current := values[consumer]; current["id"] != id || current["triggers_replace"] != link {
		t.Errorf("expected original consumer %s with link %s, got %v", id, link, current)
	}
	c.must("plan", "-detailed-exitcode")
	patches(0)
	deletes(0)
}

// An unresolved opt-in must never authorize a replacement. Keep the slow
// create at the same point and restore the saved plan's config even on error.
func checkResumeReplacementRefused(t *testing.T, c *cliRun, config string) {
	t.Helper()
	defer c.write(config)
	c.write(strings.Replace(config, `share_type   = "general"`, `share_type   = "high-speed"`, 1))
	out, code := c.runCode("plan", "-refresh=false")
	if code != 1 || !strings.Contains(out, "Changing `share_type` would replace this file store") {
		t.Fatalf("expected share_type replacement refusal with unresolved allow_replace, exit %d:\n%s", code, out)
	}
}
