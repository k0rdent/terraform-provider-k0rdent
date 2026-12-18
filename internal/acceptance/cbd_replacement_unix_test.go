//go:build unix

package acceptance

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/k0rdent/terraform-provider-k0rdent/internal/provider"
)

// A create_before_destroy replacement with an unchanged body sends a create
// for the id the old object still holds. Without create_token its random
// token can't match, so the create fails. With a fixed create_token it
// matches. Either way, the destroy of the deposed copy must not delete it.
func TestAccCreateBeforeDestroy_UnchangedReplacementKeepsTheObject(t *testing.T) {
	fakeOnly(t, "it reads the fake object past the provider after the replacement")
	t.Parallel()
	for _, tc := range cbdReplacementCases() {
		for _, token := range []bool{false, true} {
			if token && !tc.token {
				continue
			}
			modes := []string{"replace", "saved-plan", "taint", "triggered"}
			// TestAccCreateBeforeDestroy_StoppedReplacement records the known gap
			// when a dependent fails with a fixed token. Lane a's receipts will close it.
			if !token {
				modes = append(modes, "dependent-fails")
			}
			for _, mode := range modes {
				name := fmt.Sprintf("%s/%s/%s", tc.name, map[bool]string{false: "no-token", true: "fixed-token"}[token], mode)
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					checkUnchangedCBDReplacement(t, tc, token, mode)
				})
			}
		}
	}
}

type cbdReplacementCase struct {
	name, resource string
	token          bool
	config         func(id string) string
	api            func(id string) string
	cleanup        func(t *testing.T, id string)
}

func cbdReplacementCases() []cbdReplacementCase {
	scope := "/v1/regions/" + accRegion + "/projects/" + accProject + "/networking/"
	removeAt := func(api func(string) string) func(*testing.T, string) {
		return func(t *testing.T, id string) {
			if status, body := sendFake(t, http.MethodDelete, api(id), ""); status != http.StatusNoContent && status != http.StatusNotFound {
				t.Errorf("clean up %s: HTTP %d %s", api(id), status, body)
			}
		}
	}
	network := func(id string) string { return scope + "networks/" + id }
	subnet := func(id string) string { return scope + "networks/" + id + "-net/subnets/" + id }
	group := func(id string) string { return scope + "security-groups/" + id }
	peering := func(id string) string { return scope + "vpcs/vpc-" + id + "-own/peerings/" + id }
	return []cbdReplacementCase{
		{name: "cluster", resource: clusterType, token: true, config: func(id string) string { return clusterConfig(id, 1) },
			api: clusterAPIPath, cleanup: cancelAndRemoveFromFake},
		{name: "network", resource: networkType, token: true, config: func(id string) string { return evpnConfig(id, "acceptance") },
			api: network, cleanup: removeAt(network)},
		{name: "subnet", resource: subnetType, config: func(id string) string { return subnetConfig(id+"-net", id) },
			api: subnet, cleanup: func(t *testing.T, id string) {
				removeAt(subnet)(t, id)
				removeAt(network)(t, id+"-net")
			}},
		{name: "security-group", resource: securityGroupType, config: func(id string) string { return securityGroupConfig(id, false) },
			api: group, cleanup: removeAt(group)},
		{name: "vpc-peering", resource: peeringType, config: func(id string) string {
			return peeringConfig(id+"-own", id, "/v1/regions/"+accRegion+"/projects/other/networking/vpcs/vpc-inference")
		}, api: peering, cleanup: func(t *testing.T, id string) {
			removeAt(peering)(t, id)
			cancelAndRemoveFromFake(t, id+"-own")
		}},
	}
}

const cbdTokenVariable = `
variable "create_token" {
  type      = string
  ephemeral = true
}
`

func checkUnchangedCBDReplacement(t *testing.T, tc cbdReplacementCase, token bool, mode string) {
	t.Helper()
	c := newCLIRun(t)
	id := "acc-cbd-" + strings.ReplaceAll(tc.name, "security-group", "sg") + "-" + map[bool]string{false: "n", true: "t"}[token] + mode[:2]
	recorder := newPipelineRecorder(t, endpoint)
	c.addEnv(provider.EnvVar("ENDPOINT"), recorder.endpoint)
	extra := "  lifecycle {\n    create_before_destroy = true\n"
	if mode == "triggered" {
		extra += "    replace_triggered_by  = [terraform_data.trigger]\n"
	}
	extra += "  }\n"
	variable := ""
	if token {
		variable = cbdTokenVariable
		extra = "  create_token = var.create_token\n" + extra
		c.addEnv("TF_VAR_create_token", id+"-token")
	}
	base := tc.config(id)
	end := strings.LastIndex(base, "}")
	body := variable + base[:end] + extra + base[end:]
	marker := filepath.Join(c.dir, "fail-now")
	if mode == "dependent-fails" {
		body += cbdDependent(tc.resource, fmt.Sprintf("if [ -f %q ]; then exit 1; fi", marker))
	}
	const trigger = "\nresource \"terraform_data\" \"trigger\" { input = %q }\n"
	config := func(trig string) string {
		if mode == "triggered" {
			return body + fmt.Sprintf(trigger, trig)
		}
		return body
	}
	api := tc.api(id)
	t.Cleanup(func() { tc.cleanup(t, id) })
	c.write(config("original"))
	c.destroyOnCleanup()
	c.must("apply", "-auto-approve")
	uid := liveFakeUID(t, api)
	address := tc.resource + ".test"

	args := []string{"apply", "-auto-approve", "-no-color"}
	switch mode {
	case "taint":
		c.must("taint", address)
	case "triggered":
		c.write(config("changed"))
	case "saved-plan":
		c.must("plan", "-no-color", "-out=replacement.tfplan", "-replace="+address)
		args = []string{"apply", "-no-color", "replacement.tfplan"}
	case "dependent-fails":
		writeFile(t, marker, "x")
		args = append(args, "-replace="+address)
	default:
		args = append(args, "-replace="+address)
	}
	mark := recorder.mark()
	out, code := c.runCode(args...)
	if mode == "dependent-fails" {
		t.Logf("CBD181 %s token=%v mode=%s: first apply exit=%d outcome=%q", tc.name, token, mode, code, cbdOutcome(out))
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		out, code = c.runCode("apply", "-auto-approve", "-no-color")
	}
	var deletes []int
	for _, row := range recorder.snapshot()[mark:] {
		if row.method == http.MethodDelete && row.path == api {
			deletes = append(deletes, row.status)
		}
	}
	t.Logf("CBD181 %s token=%v mode=%s: exit=%d deletes=%v outcome=%q", tc.name, token, mode, code, deletes, cbdOutcome(out))

	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("after the replacement %s reads UID %q, want the original %q (exit %d, DELETEs %v):\n%s", api, got, uid, code, deletes, out)
	}
	if mode == "taint" && code != 0 {
		c.must("untaint", address)
	}
	if state := c.must("state", "pull"); strings.Contains(state, `"deposed":`) {
		t.Errorf("state keeps a deposed copy after the replacement:\n%s", out)
	}
	mustSay(t, "state after the replacement", c.must("state", "show", "-no-color", address), id)
	if held := c.heldUID(address); held != "" && held != uid {
		t.Errorf("state holds UID %q, want %q", held, uid)
	}
	// A later apply must leave the object alone too.
	out, code = c.runCode("apply", "-auto-approve", "-no-color")
	if got := liveFakeUID(t, api); got != uid {
		t.Fatalf("the apply after the replacement left %s reading UID %q, want %q (exit %d):\n%s", api, got, uid, code, out)
	}
}

func cbdDependent(resource, command string) string {
	return fmt.Sprintf(`
resource "terraform_data" "after" {
  depends_on = [%s.test]
  lifecycle {
    replace_triggered_by = [%s.test]
  }
  provisioner "local-exec" {
    command = %q
  }
}
`, resource, resource, command)
}

// liveFakeUID reads the object's UID from the fake store without advancing its
// teardown, and fails if it is gone or on its way out.
func liveFakeUID(t *testing.T, api string) string {
	t.Helper()
	status, body, err := readFakeStore(api)
	if err != nil || status != http.StatusOK {
		t.Fatalf("reading %s: HTTP %d %v", api, status, err)
	}
	var got struct{ UID, State string }
	if err := json.Unmarshal(body, &got); err != nil || got.UID == "" {
		t.Fatalf("%s names no uid: %s %v", api, body, err)
	}
	if got.State == "deleting" {
		t.Fatalf("%s is being deleted: %s", api, body)
	}
	return got.UID
}

func cbdOutcome(out string) string {
	var seen []string
	for _, line := range []string{
		"is the one this plan replaces",
		"The replacement adopted the same",
		"already exists",
		"though the create did not say so",
		"Apply complete!",
	} {
		if strings.Contains(out, line) {
			seen = append(seen, line)
		}
	}
	return strings.Join(seen, " | ")
}
