//go:build unix

package acceptance

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/hcl/v2/hclwrite"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// TestAccGeneratedCreate_WorksInGroupWritableDirectory checks that a network
// with a derived ID can be created and destroyed in a group-writable working
// directory with a relative TF_DATA_DIR.
func TestAccGeneratedCreate_WorksInGroupWritableDirectory(t *testing.T) {
	fakeOnly(t, "it creates and deletes a derived-ID network against the fake")
	t.Parallel()
	c := newCLIRun(t)
	if err := os.Chmod(c.dir, 0o775); err != nil {
		t.Fatal(err)
	}
	const token = "acc-derived-group-writable"
	c.addEnv("TF_DATA_DIR", "relative-cli-data")
	c.addEnv("TF_VAR_create_token", token)
	c.write(generatedCreateConfig(networkType, token, generatedNetworkFabric, true))
	c.destroyOnCleanup()
	c.must("plan")
	c.must("apply", "-auto-approve")
	c.must("plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	requireNoManagedState(t, c)
}

// A replacement can keep the ID that its unchanged token derives. By default
// the old object is deleted first. With create_before_destroy the create finds
// the object by its token and takes it over, as it does with a configured ID.
func TestAccGeneratedCreate_ReplacesWithTheSameToken(t *testing.T) {
	fakeOnly(t, "it compares the fake object before and after the replacement")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []string{"replace", "saved-plan", "destroy-first"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkSameTokenReplacement(t, tc, mode)
			})
		}
	}
}

func generatedNetworkCase(t *testing.T) generatedCreateCase {
	t.Helper()
	for _, tc := range generatedCreateCases() {
		if tc.resource == networkType {
			return tc
		}
	}
	t.Fatal("missing network fixture")
	return generatedCreateCase{}
}

// TestAccGeneratedCreate_ReplacesWithTheSameTokenForOtherTriggers covers a
// taint, which Terraform doesn't report to the provider, and a trigger.
func TestAccGeneratedCreate_ReplacesWithTheSameTokenForOtherTriggers(t *testing.T) {
	fakeOnly(t, "it compares the fake object before and after the replacement")
	t.Parallel()
	for _, mode := range []string{"taint", "triggered"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			checkSameTokenReplacement(t, generatedNetworkCase(t), mode)
		})
	}
}

func checkSameTokenReplacement(t *testing.T, tc generatedCreateCase, mode string) {
	t.Helper()
	c := newCLIRun(t)
	marker := "acc-derived-replace-" + tc.name + "-" + mode
	tc = applyReplacementParent(tc, c, mode)
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields
	if mode != "destroy-first" {
		fields += "  lifecycle {\n    create_before_destroy = true\n"
		if mode == "triggered" {
			fields += "    replace_triggered_by = [terraform_data.trigger]\n"
		}
		fields += "  }\n"
	}
	cfg := generatedCreateConfig(tc.resource, marker, fields, true)
	const trigger = "\nresource \"terraform_data\" \"trigger\" { input = %q }\n"
	if mode == "triggered" {
		cfg += fmt.Sprintf(trigger, "original")
	}
	c.write(tc.parent + cfg)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	id := admitted.id(t)
	api := tc.collection + "/" + id
	uid := fakeUID(t, api)
	address := tc.resource + ".test"

	args := []string{"apply", "-auto-approve", "-no-color"}
	switch mode {
	case "taint":
		c.must("taint", address)
	case "triggered":
		c.write(tc.parent + strings.Replace(cfg, fmt.Sprintf(trigger, "original"), fmt.Sprintf(trigger, "changed"), 1))
	case "saved-plan":
		c.must("plan", "-out=replacement.tfplan", "-replace="+address)
		args = []string{"apply", "-no-color", "replacement.tfplan"}
	default:
		args = append(args, "-replace="+address)
	}
	out := c.must(args...)
	deletes := 0
	for _, request := range recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == api && request.status/100 == 2 {
			deletes++
		}
	}
	got := fakeUID(t, api)
	if mode == "destroy-first" {
		requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated, http.StatusCreated)
		if got == uid || deletes != 1 {
			t.Errorf("the replacement sent %d DELETEs and left the UID %q, want one and another UID than %q", deletes, got, uid)
		}
	} else {
		mustSay(t, "replacement", out, "The replacement adopted the same object")
		requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
		if got != uid || deletes != 0 {
			t.Errorf("the replacement sent %d DELETEs and left the UID %q, want none and %q", deletes, got, uid)
		}
	}
	mustSay(t, "state after the replacement", c.must("state", "show", "-no-color", address), id, got)
	c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
	c.must("destroy", "-auto-approve")
	if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
		t.Errorf("the destroy left %s reading HTTP %d, %v", api, status, err)
	}
}

// A changed fixed setting replaces the object under the same token. A
// create_before_destroy replacement can't take the object over then, so the
// apply stops and the object and its row stay. A destroy works in each state.
func TestAccGeneratedCreate_ChangesAFixedSettingWithTheSameToken(t *testing.T) {
	fakeOnly(t, "it compares the fake network before and after the change")
	t.Parallel()
	for _, mode := range []string{"destroy-first", "create-first", "destroy before the apply"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			tc := generatedNetworkCase(t)
			c := newCLIRun(t)
			marker := "acc-derived-fixed-" + strings.ReplaceAll(mode, " ", "-")
			c.addEnv("TF_VAR_create_token", marker)
			_, admitted := recordGeneratedCreates(t, c, tc.collection)
			fields := tc.fields + "  allow_replace = true\n"
			if mode == "create-first" {
				fields += "  lifecycle {\n    create_before_destroy = true\n  }\n"
			}
			cfg := generatedCreateConfig(tc.resource, marker, fields, true)
			c.write(cfg)
			c.destroyOnCleanup()
			c.must("apply", "-auto-approve")
			api := tc.collection + "/" + admitted.id(t)
			uid := fakeUID(t, api)
			c.write(strings.Replace(cfg, "l3vpn", "l2vpn", 1))
			switch mode {
			case "destroy-first":
				c.must("apply", "-auto-approve")
				if got := fakeUID(t, api); got == uid {
					t.Errorf("the network still has the UID %q", uid)
				}
				c.step("plan after it", 0, "No changes", "plan", "-detailed-exitcode")
			case "create-first":
				c.step("the replacement", 1, "Cannot confirm a create-only setting", "apply", "-auto-approve")
				if got := fakeUID(t, api); got != uid {
					t.Errorf("the refused replacement left the UID %q, want %q", got, uid)
				}
				c.holds(tc.resource+".test", api)
			}
			c.must("plan", "-destroy")
			c.must("destroy", "-auto-approve")
			if status, _, err := readFake(api); status != http.StatusNotFound || err != nil {
				t.Errorf("the destroy left %s reading HTTP %d, %v", api, status, err)
			}
		})
	}
}

func TestAccGeneratedCreate_RefusesSharedTokenAcrossAddresses(t *testing.T) {
	fakeOnly(t, "it checks a rejected pair of addresses sends no creates")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.resource != networkType && tc.resource != fileStoreType {
			continue
		}
		for _, variant := range []string{"independent", "ordered"} {
			t.Run(tc.name+"/"+variant, func(t *testing.T) {
				t.Parallel()
				checkSharedTokenAddresses(t, tc, variant)
			})
		}
	}
}

func checkSharedTokenAddresses(t *testing.T, tc generatedCreateCase, variant string) {
	t.Helper()
	c := newCLIRun(t)
	marker := "acc-shared-address-" + tc.name + "-" + variant
	c.addEnv("TF_VAR_create_token", marker)
	recorder, _ := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields
	if variant == "ordered" {
		fields += "  depends_on = [" + tc.resource + ".a]\n"
	}
	config := claimTokenVariable + fmt.Sprintf(`resource %[1]q "a" {
  display_name = "%[2]s-a"
%[3]s%[4]s}
resource %[1]q "b" {
  display_name = "%[2]s-b"
%[3]s%[5]s}
`, tc.resource, marker, claimTokenInput, tc.fields, fields)
	c.write(string(hclwrite.Format([]byte(config))))
	for _, args := range [][]string{{"plan", "-no-color"}, {"apply", "-auto-approve", "-no-color"}} {
		out, code := c.runCode(args...)
		if code != 1 {
			t.Errorf("%s exited %d, want 1:\n%s", args[0], code, out)
		}
		mustSay(t, args[0], out, "Duplicate create token")
	}
	requireGeneratedCreatePosts(t, recorder, tc.collection)
	requireNoManagedState(t, c)
}

func applyReplacementParent(tc generatedCreateCase, c *cliRun, mode string) generatedCreateCase {
	if tc.parent != "" {
		original := tc.parentID[strings.LastIndex(tc.parentID, "/")+1:]
		rename := strings.NewReplacer(original, strings.Replace(original, "acc-derived-", "acc-"+mode+"-", 1))
		tc.parent = rename.Replace(tc.parent)
		tc.collection = rename.Replace(tc.collection)
		tc.fields = rename.Replace(tc.fields)
		c.write(tc.parent)
		c.must("apply", "-auto-approve")
	}
	return tc
}

func TestAccGeneratedCreate_KeepsTheAdoptedObjectWhenRefreshIsSkipped(t *testing.T) {
	fakeOnly(t, "it checks the fake object survives deposed cleanup")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []string{"apply", "saved-plan"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkTaintedReplacement(t, tc, mode, "-refresh=false", "")
			})
			t.Run(tc.name+"/"+mode+"/refreshed", func(t *testing.T) {
				t.Parallel()
				checkTaintedReplacement(t, tc, mode, "-refresh=true", "")
			})
		}
	}
}

// checkTaintedReplacement replaces a tainted object with create_before_destroy
// and the same token, in one apply. The create takes the object over, so the
// delete of the old row has to leave it alone.
func checkTaintedReplacement(t *testing.T, tc generatedCreateCase, mode, refresh, id string) {
	t.Helper()
	c := newCLIRun(t)
	run := mode + strings.TrimPrefix(refresh, "-refresh=")
	tc = applyReplacementParent(tc, c, "replaced-"+run)
	marker := "acc-derived-replaced-" + tc.name + "-" + run
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, fields, true))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	if id == "" {
		id = admitted.id(t)
	}
	api := tc.collection + "/" + id
	uid := fakeUID(t, api)
	address := tc.resource + ".test"
	c.must("taint", address)

	var out, planned string
	var code int
	if mode == "saved-plan" {
		planned = c.must("plan", refresh, "-out=replacement.tfplan", "-no-color")
		out, code = c.runCode("apply", "-no-color", "replacement.tfplan")
	} else {
		out, code = c.runCode("apply", "-auto-approve", refresh, "-no-color")
		planned = out
	}
	if code != 0 {
		t.Fatalf("replacing with the same token exited %d:\n%s", code, out)
	}
	mustSay(t, "deposed delete skipped", out, "The replacement adopted the same object", "new `create_token`")
	if tc.resource != clusterType {
		mustSay(t, "plan to replace the tainted object", planned,
			"An object already exists at the derived ID", "change `create_token` instead")
	}
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	for _, request := range recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == api {
			t.Errorf("replacement sent DELETE to %s (HTTP %d)", api, request.status)
		}
	}
	if got := fakeUID(t, api); got != uid {
		t.Errorf("replacement changed UID from %q to %q", uid, got)
	}
	mustSay(t, "current state after replacement", c.must("state", "show", "-no-color", address), id)
	if state := c.must("state", "pull"); strings.Contains(state, `"deposed":`) {
		t.Error("replacement kept a deposed copy in state")
	}

	c.must("plan", "-detailed-exitcode", "-no-color")
	c.must("destroy", "-auto-approve", "-no-color")
	status, _, err := readFake(api)
	if status != http.StatusNotFound || err != nil {
		t.Fatalf("genuine destroy left %s reading HTTP %d, %v", api, status, err)
	}
}

func TestAccGeneratedCreate_RecreatesBetweenTestFiles(t *testing.T) {
	fakeOnly(t, "it checks both test files create and destroy the same fake network")
	t.Parallel()
	c := newCLIRun(t)
	marker := "acc-derived-testfiles"
	collection := generatedProjectPath + accProject + "/networking/networks"
	recorder, admitted := recordGeneratedCreates(t, c, collection)
	c.write(generatedCreateConfig(networkType, marker, generatedNetworkFabric, true))

	tests := filepath.Join(c.dir, "tests")
	if err := os.Mkdir(tests, 0o700); err != nil {
		t.Fatal(err)
	}
	const testFile = `variables {
  create_token = %q
}

run %q {
  command = apply
}
`
	writeFile(t, filepath.Join(tests, "first.tftest.hcl"), fmt.Sprintf(testFile, marker, "first"))
	writeFile(t, filepath.Join(tests, "second.tftest.hcl"), fmt.Sprintf(testFile, marker, "second"))
	c.must("test", "-no-color")
	requireGeneratedCreatePosts(t, recorder, collection, http.StatusCreated, http.StatusCreated)
	id := admitted.id(t)
	if second := admitted.idAt(t, 1); second != id {
		t.Fatalf("test files created %q and %q, want the same derived ID", id, second)
	}
	api := collection + "/" + id
	deletes := 0
	for _, request := range recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == api && request.status == http.StatusNoContent {
			deletes++
		}
	}
	if deletes != 2 {
		t.Errorf("test file teardowns sent %d successful DELETEs, want two", deletes)
	}
	status, _, err := readFake(api)
	if status != http.StatusNotFound || err != nil {
		t.Fatalf("test file teardowns left %s reading HTTP %d, %v", api, status, err)
	}
}

func TestAccGeneratedCreate_DeletesImportedHandoff(t *testing.T) {
	fakeOnly(t, "it observes the imported object's teardown")
	t.Parallel()
	for _, mode := range []string{"same-state", "separate-state"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			if mode == "same-state" {
				skipUnderOpenTofu(t, openTofuHasNoTestStateKey)
			}
			checkDerivedImportHandoff(t, mode)
		})
	}
}

func checkDerivedImportHandoff(t *testing.T, mode string) {
	t.Helper()
	c := newCLIRun(t)
	marker := "acc-derived-import-" + mode
	collection := generatedProjectPath + accProject + "/networking/networks"
	recorder, admitted := recordGeneratedCreates(t, c, collection)
	var removed, stateKey string
	if mode == "same-state" {
		removed = fmt.Sprintf(`
removed {
  from = %s.test
  lifecycle {
    destroy = false
  }
}
`, networkType)
		stateKey = "  state_key = \"shared\"\n"
	}
	// Terraform 1.15 requires the import block in the root module, so the
	// create run uses the alternate module.
	module := filepath.Join(c.dir, "create")
	tests := filepath.Join(c.dir, "tests")
	for _, dir := range []string{module, tests} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(module, "main.tf"), fmt.Sprintf(`terraform {
  required_providers {
    %[1]s = { source = %[2]q }
  }
}
%[3]s
output "id" { value = one(%[4]s.test[*].id) }
`, provider.ProviderTypeName, provider.RegistryNamespace+"/"+provider.ProviderTypeName,
		generatedCreateConfig(networkType, marker, generatedNetworkFabric+"  count = 1\n", true), networkType))
	handoff := fmt.Sprintf(`
variable "id" { type = string }
%[1]s
import {
  to = %[2]s.imported
  id = var.id
}
resource %[2]q "imported" {
  id = var.id
  display_name = %[3]q
%[4]s}
`, removed, networkType, marker, generatedNetworkFabric)
	c.write(string(hclwrite.Format([]byte(handoff))))
	runs := fmt.Sprintf(`
run "create" {
  command = apply
%[2]s  module {
    source = "./create"
  }
  variables {
    create_token = %[1]q
  }
}
run "handoff" {
  command = apply
%[2]s  variables {
    id = run.create.id
  }
}
`, marker, stateKey)
	writeFile(t, filepath.Join(tests, "handoff.tftest.hcl"), string(hclwrite.Format([]byte(runs))))
	c.must("get")
	out := c.must("test", "-no-color")
	requireGeneratedCreatePosts(t, recorder, collection, http.StatusCreated)
	api := collection + "/" + admitted.id(t)
	t.Cleanup(func() { removeGeneratedCreateFixture(t, api) })
	deletes := 0
	for _, request := range recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == api && request.status/100 == 2 {
			deletes++
		}
	}
	status, _, err := readFake(api)
	if deletes != 1 || status != http.StatusNotFound || err != nil {
		t.Errorf("handoff teardown sent %d successful DELETEs and left %s reading HTTP %d, %v", deletes, api, status, err)
	}
	if strings.Contains(out, "The replacement adopted the same object") {
		t.Errorf("handoff teardown reported an adoption:\n%s", out)
	}
}

func TestAccGeneratedCreate_DeletesTheOldObjectBeforeReplacingIt(t *testing.T) {
	fakeOnly(t, "it checks the order of a genuine replacement on the fake")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []string{"apply", "saved-plan"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				t.Parallel()
				checkDestroyFirstReplacement(t, tc, mode)
			})
		}
	}
}

func checkDestroyFirstReplacement(t *testing.T, tc generatedCreateCase, mode string) {
	t.Helper()
	c := newCLIRun(t)
	tc = applyReplacementParent(tc, c, "destroy-first-"+mode)
	name := "acc-derived-destroy-first-" + tc.name + "-" + mode
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	c.write(tc.parent + generatedCreateConfig(tc.resource, name, tc.fields, true))
	c.addEnv("TF_VAR_create_token", name+"-original")
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	id := admitted.id(t)

	c.addEnv("TF_VAR_create_token", name+"-new")
	replace := "-replace=" + tc.resource + ".test"
	if mode == "saved-plan" {
		c.must("plan", "-refresh=false", "-out=replacement.tfplan", replace)
		c.must("apply", "replacement.tfplan")
	} else {
		c.must("apply", "-auto-approve", "-refresh=false", replace)
	}
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated, http.StatusCreated)
	if replacement := admitted.idAt(t, 1); replacement == id {
		t.Fatalf("replacement reused the old ID %q", id)
	}
	var removed bool
	createdAfterDelete := false
	for _, request := range recorder.snapshot() {
		switch {
		case request.method == http.MethodDelete && request.path == tc.collection+"/"+id && request.status/100 == 2:
			removed = true
		case removed && request.method == http.MethodPost && request.path == tc.collection && request.status == http.StatusCreated:
			createdAfterDelete = true
		}
	}
	if !createdAfterDelete {
		t.Error("the old object was not deleted before the replacement was created")
	}
}
