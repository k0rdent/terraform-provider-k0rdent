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

func TestAccGeneratedCreate_PlansInGroupWritableDirectory(t *testing.T) {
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
	out, code := c.runCode("plan")
	if code != 1 {
		t.Fatalf("plan with shared parents exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "derived create plan", out, "Could not reserve the derived create ID", "Set TF_DATA_DIR", "protected parent directories")
	requireNoManagedState(t, c)

	data := t.TempDir()
	c.addEnv("TF_DATA_DIR", data)
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	c.addEnv("TF_DATA_DIR", "relative-cli-data")
	defer c.addEnv("TF_DATA_DIR", data)
	out, code = c.runCode("destroy", "-auto-approve")
	if code != 1 {
		t.Fatalf("destroy with shared parents exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "derived delete", out, "Could not check the derived create before deleting", "Set TF_DATA_DIR", "protected parent directories")
	c.must("state", "show", networkAddr)
}

func TestAccGeneratedCreate_RefusesSameTokenReplacement(t *testing.T) {
	fakeOnly(t, "it checks the original fake object survives a refused replacement")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		for _, mode := range []struct {
			name string
			args []string
		}{
			{"replace", []string{"apply", "-auto-approve"}},
			{"saved-plan", []string{"plan", "-out=replacement.tfplan"}},
		} {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				t.Parallel()
				checkSameTokenReplacement(t, tc, mode.name, mode.args)
			})
		}
	}
}

func TestAccGeneratedCreate_RefusesSameTokenForOtherReplacementTriggers(t *testing.T) {
	fakeOnly(t, "it checks the original fake object survives a refused replacement")
	t.Parallel()
	for _, mode := range []string{"destroy-first", "taint", "triggered"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			for _, tc := range generatedCreateCases() {
				if tc.resource == networkType {
					checkSameTokenReplacement(t, tc, mode, []string{"apply", "-auto-approve"})
					return
				}
			}
			t.Fatal("missing network fixture")
		})
	}
}

func checkSameTokenReplacement(t *testing.T, tc generatedCreateCase, mode string, args []string) {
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

	args = append(append([]string{}, args...), "-no-color")
	switch mode {
	case "taint":
		c.must("taint", address)
		t.Cleanup(func() { c.must("untaint", address) })
	case "triggered":
		c.write(tc.parent + strings.Replace(cfg, fmt.Sprintf(trigger, "original"), fmt.Sprintf(trigger, "changed"), 1))
		t.Cleanup(func() { c.write(tc.parent + cfg) })
	default:
		args = append(args, "-replace="+address)
	}
	out, code := c.runCode(args...)
	if code != 1 {
		t.Errorf("replacement exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "replacement refusal", out, "Change `create_token`", "destroy-first")
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	for _, request := range recorder.snapshot() {
		if request.method == http.MethodDelete && request.path == api {
			t.Errorf("replacement sent DELETE to %s", api)
		}
	}
	if got := fakeUID(t, api); got != uid {
		t.Errorf("replacement changed UID from %q to %q", uid, got)
	}
	mustSay(t, "state after refusal", c.must("state", "show", "-no-color", address), id)
}

func TestAccGeneratedCreate_RefusesSharedTokenAcrossProviderAliases(t *testing.T) {
	fakeOnly(t, "it checks a rejected pair of aliases sends no creates")
	t.Parallel()
	for _, tc := range generatedCreateCases() {
		if tc.resource != networkType && tc.resource != fileStoreType {
			continue
		}
		for _, variant := range []string{"independent", "ordered", "ordered-temporary"} {
			t.Run(tc.name+"/"+variant, func(t *testing.T) {
				t.Parallel()
				checkSharedTokenAliases(t, tc, variant)
			})
		}
	}
}

func checkSharedTokenAliases(t *testing.T, tc generatedCreateCase, variant string) {
	t.Helper()
	c := newCLIRun(t)
	marker := "acc-shared-alias-" + tc.name + "-" + variant
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields
	if variant == "ordered-temporary" {
		if err := os.Chmod(c.dir, 0o775); err != nil {
			t.Fatal(err)
		}
		c.addEnv("TF_DATA_DIR", t.TempDir())
	}
	if strings.HasPrefix(variant, "ordered") {
		fields += "  depends_on = [" + tc.resource + ".a]\n"
	}
	config := claimTokenVariable + fmt.Sprintf(`provider %[1]q {}
provider %[1]q {
  alias = "b"
}
resource %[2]q "a" {
  display_name = "%[3]s-a"
%[4]s%[5]s}
resource %[2]q "b" {
  provider = %[1]s.b
  display_name = "%[3]s-b"
%[4]s%[6]s}
`, provider.ProviderTypeName, tc.resource, marker, claimTokenInput, tc.fields, fields)
	c.write(string(hclwrite.Format([]byte(config))))
	out, code := c.runCode("plan", "-no-color")
	if code != 0 {
		mustSay(t, "plan duplicate token refusal", out, "Duplicate create token")
	}
	t.Logf("plan exit = %d", code)
	requireGeneratedCreatePosts(t, recorder, tc.collection)
	out, code = c.runCode("apply", "-auto-approve", "-no-color")
	if code != 1 {
		t.Errorf("apply exited %d, want 1:\n%s", code, out)
	}
	mustSay(t, "apply duplicate token refusal", out, "Duplicate create token")
	admitted.recorder.mu.Lock()
	creates := len(admitted.ids)
	admitted.recorder.mu.Unlock()
	if creates == 0 {
		requireGeneratedCreatePosts(t, recorder, tc.collection)
		requireNoManagedState(t, c)
		return
	}
	requireGeneratedCreatePosts(t, recorder, tc.collection, http.StatusCreated)
	c.destroyOnCleanup()
	id := admitted.id(t)
	list := strings.Fields(c.must("state", "list"))
	if len(list) != 1 || list[0] != tc.resource+".a" && list[0] != tc.resource+".b" {
		t.Fatalf("state contains %v, want exactly one of the two addresses", list)
	}
	mustSay(t, "state after duplicate refusal", c.must("state", "show", "-no-color", list[0]), id)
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
				checkTaintedReplacementWithoutRefresh(t, tc, mode)
			})
		}
	}
}

func checkTaintedReplacementWithoutRefresh(t *testing.T, tc generatedCreateCase, mode string) {
	t.Helper()
	c := newCLIRun(t)
	tc = applyReplacementParent(tc, c, "no-refresh-"+mode)
	marker := "acc-derived-no-refresh-" + tc.name + "-" + mode
	c.addEnv("TF_VAR_create_token", marker)
	recorder, admitted := recordGeneratedCreates(t, c, tc.collection)
	fields := tc.fields + "  lifecycle {\n    create_before_destroy = true\n  }\n"
	c.write(tc.parent + generatedCreateConfig(tc.resource, marker, fields, true))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	id := admitted.id(t)
	api := tc.collection + "/" + id
	uid := fakeUID(t, api)
	address := tc.resource + ".test"
	c.must("taint", address)

	var out, planned string
	var code int
	if mode == "saved-plan" {
		planned = c.must("plan", "-refresh=false", "-out=replacement.tfplan", "-no-color")
		out, code = c.runCode("apply", "-no-color", "replacement.tfplan")
	} else {
		out, code = c.runCode("apply", "-auto-approve", "-refresh=false", "-no-color")
		planned = out
	}
	if tc.adoptsExisting {
		if code != 0 {
			t.Fatalf("replacing with the same token exited %d:\n%s", code, out)
		}
		mustSay(t, "deposed delete skipped", out, "The replacement adopted the same object", "new `create_token`")
	} else {
		if code != 1 {
			t.Fatalf("replacing an import-only resource with the same token exited %d:\n%s", code, out)
		}
		mustSay(t, "existing replacement requires import", out, "already exists", "terraform import <address> "+tc.generatedImportID(id))
	}
	mustSay(t, "plan to replace the tainted object", planned,
		"An object already exists at the derived ID", "change `create_token` instead")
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

	if !tc.adoptsExisting {
		c.must("untaint", address)
	}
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
